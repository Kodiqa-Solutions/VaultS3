package s3

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketcrypto"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// validateEndpointURL prevents SSRF by blocking private/internal URLs.
// validateEndpointURL checks a webhook or function URL when it is saved. With
// allowPrivate (the operator's notifications.allow_private_webhooks or
// lambda.allow_private_endpoints) only the metadata service is refused, so the
// save-time check agrees with the dial-time guard the operator relaxed. It used
// to refuse private addresses regardless, so the option could not be used.
func validateEndpointURL(rawURL string, allowPrivate bool) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("URL scheme must be http or https")
	}
	host := u.Hostname()
	if allowPrivate {
		if strings.HasPrefix(host, "169.254.") || host == "metadata.google.internal" || host == "fd00:ec2::254" {
			return fmt.Errorf("URL must not point to metadata service")
		}
		return nil
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" {
		return fmt.Errorf("URL must not point to localhost")
	}
	if strings.HasPrefix(host, "169.254.") || host == "metadata.google.internal" {
		return fmt.Errorf("URL must not point to metadata service")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("URL must not point to loopback or link-local address")
		}
		privateRanges := []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}
		for _, cidr := range privateRanges {
			_, network, _ := net.ParseCIDR(cidr)
			if network.Contains(ip) {
				return fmt.Errorf("URL must not point to private network")
			}
		}
	}
	return nil
}

type BucketHandler struct {
	storedUsage          bool // see ObjectHandler.storedUsage
	allowPrivateWebhooks bool
	allowPrivateLambda   bool
	store                metadata.StoreAPI
	engine               storage.Engine
	keyMgr               *bucketcrypto.Manager // per-bucket encryption keys (nil if unconfigured)
	// perBucketMode is encryption.per_bucket, the only mode in which this server
	// encrypts per bucket rather than server-wide.
	perBucketMode bool
	// clusterConverge blocks until the cluster has applied this node's writes and
	// returns the peers that did not confirm. Nil on a single node.
	clusterConverge func() []string
	// Server-wide durability defaults, reported for buckets that set no override
	// of their own (issue #39).
	defaultErasure  bool
	defaultReplicas int
}

// ListBuckets responds to GET / with a list of all buckets.
func (h *BucketHandler) ListBuckets(w http.ResponseWriter, r *http.Request) {
	buckets, err := h.store.ListBuckets()
	if err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	type xmlBucket struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	type xmlResponse struct {
		XMLName xml.Name    `xml:"ListAllMyBucketsResult"`
		Xmlns   string      `xml:"xmlns,attr"`
		Owner   xmlOwner    `xml:"Owner"`
		Buckets []xmlBucket `xml:"Buckets>Bucket"`
	}

	// Filter by prefix if specified
	prefix := r.URL.Query().Get("prefix")

	resp := xmlResponse{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Owner: xmlOwner{ID: "vaults3", DisplayName: "VaultS3"},
	}
	for _, b := range buckets {
		if prefix != "" && !strings.HasPrefix(b.Name, prefix) {
			continue
		}
		resp.Buckets = append(resp.Buckets, xmlBucket{
			Name:         b.Name,
			CreationDate: b.CreatedAt.Format(time.RFC3339),
		})
	}

	writeXML(w, http.StatusOK, resp)
}

// CreateBucket handles PUT /{bucket}.
func (h *BucketHandler) CreateBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if !isValidBucketName(bucket) {
		writeS3Error(w, "InvalidBucketName", "Invalid bucket name", http.StatusBadRequest)
		return
	}

	if h.store.BucketExists(bucket) {
		writeS3Error(w, "BucketAlreadyExists", "The requested bucket name is not available.", http.StatusConflict)
		return
	}
	if err := h.store.CreateBucket(bucket); err != nil {
		// A concurrent create (or a replicated one this node hadn't seen) races here;
		// treat only an "already exists" error as 409 and surface a clean message —
		// don't leak the internal cluster error, and don't misreport a genuine
		// failure (e.g. an unreachable leader) as BucketAlreadyExists.
		if strings.Contains(err.Error(), "already exists") {
			writeS3Error(w, "BucketAlreadyExists", "The requested bucket name is not available.", http.StatusConflict)
			return
		}
		slog.Error("create bucket", "bucket", bucket, "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	if err := h.engine.CreateBucketDir(bucket); err != nil {
		h.store.DeleteBucket(bucket) // rollback
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	// A bucket created with object lock enabled requires versioning, which AWS turns
	// on automatically. Enable it and record the object-lock state so retention is
	// stored on versions and GetObjectLockConfiguration reports the true state.
	if strings.EqualFold(r.Header.Get("X-Amz-Bucket-Object-Lock-Enabled"), "true") {
		if err := h.store.SetBucketVersioning(bucket, "Enabled"); err != nil {
			slog.Error("create bucket: could not enable versioning for object lock", "bucket", bucket, "error", err)
			writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
			return
		}
		if err := h.store.SetBucketObjectLockEnabled(bucket, true); err != nil {
			slog.Error("create bucket: could not enable object lock", "bucket", bucket, "error", err)
			writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Location", "/"+bucket)
	w.WriteHeader(http.StatusOK)
}

// bucketDeletePatience is how long a bucket delete waits for writes committing
// in the bucket to end. A variable for tests.
var bucketDeletePatience = 10 * time.Second

// DeleteBucket handles DELETE /{bucket}.
func (h *BucketHandler) DeleteBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	// No write commits in the bucket on this node from the emptiness check to
	// the end of the delete, and one that waited finds the bucket gone (see
	// storage.LockBucketDelete). A PUT committing in between used to be answered
	// 200 and then wiped, or to leave its record and file behind for a bucket
	// created later under the same name.
	unlockGate, ok := storage.LockBucketDelete(bucket, bucketDeletePatience)
	if !ok {
		writeS3Error(w, "OperationAborted", "Objects are being written to the bucket, please retry", http.StatusConflict)
		return
	}
	defer unlockGate()

	// A bucket is empty only when the metadata store holds no object, version
	// or delete marker for it AND nothing is left on disk. The disk walk
	// skipped .vs/ before 5.0.11, so a versioning enabled bucket looked empty
	// and was deleted with every object in it, locked ones included.
	hasData, err := metadata.BucketHasData(h.store, bucket)
	if err != nil {
		slog.Error("could not tell whether a bucket is empty, refusing to delete it", "bucket", bucket, "error", err)
		writeS3Error(w, "ServiceUnavailable", "Could not confirm the bucket is empty, retry the request", http.StatusServiceUnavailable)
		return
	}
	if hasData {
		writeS3Error(w, "BucketNotEmpty", "The bucket you tried to delete is not empty. Delete every object version and delete marker first", http.StatusConflict)
		return
	}
	objects, _, err := h.engine.ListObjects(bucket, "", "", 1)
	if errors.Is(err, fs.ErrNotExist) {
		// No folder here holds nothing. On a cluster the folder is made only
		// on the node that created the bucket and on those a write landed on,
		// so a delete served by another node found none and answered 500.
		objects, err = nil, nil
	}
	if err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	if len(objects) > 0 {
		writeS3Error(w, "BucketNotEmpty", "Bucket is not empty", http.StatusConflict)
		return
	}

	// Two phases, object metadata first. With sharded metadata a bucket's object
	// records live in the shard that owns the bucket rather than beside the
	// bucket record, so removing the bucket while that shard is unreachable
	// would leave records nothing owns, which a bucket recreated under the same
	// name would then inherit (issue #50).
	if err := h.store.DeleteBucketObjectMeta(bucket); err != nil {
		if metadata.IsBucketNotEmpty(err) {
			// Written through another node after the check above.
			writeS3Error(w, "BucketNotEmpty", "Bucket is not empty", http.StatusConflict)
			return
		}
		slog.Error("could not clear a bucket's object metadata before deleting it",
			"bucket", bucket, "error", err)
		writeS3Error(w, "ServiceUnavailable",
			"The bucket's object metadata could not be cleared, retry the request", http.StatusServiceUnavailable)
		return
	}
	if err := h.store.DeleteBucket(bucket); err != nil {
		if metadata.IsBucketNotEmpty(err) {
			writeS3Error(w, "BucketNotEmpty", "Bucket is not empty", http.StatusConflict)
			return
		}
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	// The folder goes last. The metadata steps above can still refuse the
	// delete (a write committed through another node), and removing it first
	// destroyed this node's files of a bucket that went on to exist. Once the
	// bucket is gone, a folder that could not be removed holds nothing the
	// server serves, so the delete stands and the failure is logged.
	if err := h.engine.DeleteBucketDir(bucket); err != nil {
		slog.Error("bucket deleted, but its folder could not be removed", "bucket", bucket, "error", err)
	}

	w.WriteHeader(http.StatusNoContent)
}

// HeadBucket handles HEAD /{bucket}.
func (h *BucketHandler) HeadBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// PutBucketPolicy handles PUT /{bucket}?policy.
func (h *BucketHandler) PutBucketPolicy(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 20*1024)) // 20KB limit
	if err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	// Validate JSON
	var js json.RawMessage
	if err := json.Unmarshal(body, &js); err != nil {
		writeS3Error(w, "MalformedPolicy", "Policy is not valid JSON", http.StatusBadRequest)
		return
	}
	// A policy that is JSON but not one this server can read was stored,
	// and then none of its Deny statements applied.
	if err := metadata.ValidateBucketPolicy(body); err != nil {
		writeS3Error(w, "MalformedPolicy", "Policy has invalid elements: "+err.Error(), http.StatusBadRequest)
		return
	}
	// BlockPublicPolicy refuses a public policy, as AWS does. It was only
	// read when serving, so the policy was stored and kept waiting: turning
	// the block off published the bucket at once, with no second request.
	if h.policyBlockedAsPublic(bucket, body) {
		writeS3Error(w, "AccessDenied", "Access Denied: Public Access Block BlockPublicPolicy refuses a public bucket policy", http.StatusForbidden)
		return
	}

	if err := h.store.PutBucketPolicy(bucket, body); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// policyBlockedAsPublic reports that the bucket's Public Access Block has
// BlockPublicPolicy on and the policy would grant something to everyone
// (metadata.BucketPolicyIsPublic).
func (h *BucketHandler) policyBlockedAsPublic(bucket string, policy []byte) bool {
	pab, err := h.store.GetPublicAccessBlock(bucket)
	if err != nil || pab == nil || !pab.BlockPublicPolicy {
		return false
	}
	return metadata.BucketPolicyIsPublic(policy)
}

// GetBucketPolicy handles GET /{bucket}?policy.
func (h *BucketHandler) GetBucketPolicy(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	policy, err := h.store.GetBucketPolicy(bucket)
	if err != nil {
		writeS3Error(w, "NoSuchBucketPolicy", "Bucket policy does not exist", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(policy)
}

// DeleteBucketPolicy handles DELETE /{bucket}?policy.
func (h *BucketHandler) DeleteBucketPolicy(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	h.store.DeleteBucketPolicy(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// PutBucketQuota handles PUT /{bucket}?quota.
func (h *BucketHandler) PutBucketQuota(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	var req struct {
		MaxSizeBytes int64 `json:"max_size_bytes"`
		MaxObjects   int64 `json:"max_objects"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedJSON", "Could not parse request body", http.StatusBadRequest)
		return
	}

	if err := h.store.UpdateBucketQuota(bucket, req.MaxSizeBytes, req.MaxObjects); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// PutBucketDurability handles PUT /{bucket}?durability, setting how much
// protection a bucket's data gets: whether new objects are erasure coded, and how
// many cluster nodes hold a copy (issue #39).
//
// Either field may be omitted or null to inherit the server default. Existing
// objects keep the layout they were written with; only later writes change.
func (h *BucketHandler) PutBucketDurability(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	var req struct {
		ErasureEnabled *bool `json:"erasure_enabled"`
		ReplicaCount   *int  `json:"replica_count"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedJSON", "Could not parse request body", http.StatusBadRequest)
		return
	}
	if req.ReplicaCount != nil && *req.ReplicaCount < 1 {
		writeS3Error(w, "InvalidArgument", "replica_count must be at least 1", http.StatusBadRequest)
		return
	}

	if err := h.store.SetBucketDurability(bucket, req.ErasureEnabled, req.ReplicaCount); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// GetBucketDurability handles GET /{bucket}?durability, reporting the settings in
// force and whether each one is the bucket's own choice or the server default.
func (h *BucketHandler) GetBucketDurability(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	d := h.store.BucketDurability(bucket, h.defaultErasure, h.defaultReplicas)
	resp := struct {
		ErasureEnabled  bool `json:"erasure_enabled"`
		ReplicaCount    int  `json:"replica_count"`
		ErasureExplicit bool `json:"erasure_explicit"`
		ReplicaExplicit bool `json:"replica_explicit"`
	}{d.ErasureEnabled, d.ReplicaCount, d.ErasureExplicit, d.ReplicaExplicit}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

// GetBucketQuota handles GET /{bucket}?quota.
func (h *BucketHandler) GetBucketQuota(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	info, err := h.store.GetBucket(bucket)
	if err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	currentSize, currentCount := bucketUsage(h.store, h.engine, h.storedUsage, bucket)

	resp := struct {
		MaxSizeBytes int64 `json:"max_size_bytes"`
		MaxObjects   int64 `json:"max_objects"`
		CurrentSize  int64 `json:"current_size_bytes"`
		CurrentCount int64 `json:"current_object_count"`
	}{
		MaxSizeBytes: info.MaxSizeBytes,
		MaxObjects:   info.MaxObjects,
		CurrentSize:  currentSize,
		CurrentCount: currentCount,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

// PutBucketLifecycle handles PUT /{bucket}?lifecycle.
func (h *BucketHandler) PutBucketLifecycle(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	// Every element the server cannot honour is parsed so it can be refused.
	// Parsing only Filter>Prefix and Expiration>Days used to drop the rest in
	// silence: a rule-level <Prefix>, a Tag, an And or a size filter all came
	// out as an empty filter, so a rule meant for "logs/" or for one tag was
	// stored as "expire every object in the bucket", and only the first of
	// several rules was kept. A refusal is a 501 the caller can see. A widened
	// rule deletes data nobody asked to delete.
	var req struct {
		XMLName xml.Name `xml:"LifecycleConfiguration"`
		Rules   []struct {
			ID         string  `xml:"ID"`
			Prefix     *string `xml:"Prefix"`
			Expiration *struct {
				Days                      int    `xml:"Days"`
				Date                      string `xml:"Date"`
				ExpiredObjectDeleteMarker *bool  `xml:"ExpiredObjectDeleteMarker"`
			} `xml:"Expiration"`
			AbortIncompleteMultipartUpload struct {
				DaysAfterInitiation int `xml:"DaysAfterInitiation"`
			} `xml:"AbortIncompleteMultipartUpload"`
			Filter *struct {
				Prefix                *string   `xml:"Prefix"`
				Tag                   *struct{} `xml:"Tag"`
				And                   *struct{} `xml:"And"`
				ObjectSizeGreaterThan *int64    `xml:"ObjectSizeGreaterThan"`
				ObjectSizeLessThan    *int64    `xml:"ObjectSizeLessThan"`
			} `xml:"Filter"`
			NoncurrentVersionExpiration  *struct{}  `xml:"NoncurrentVersionExpiration"`
			Transitions                  []struct{} `xml:"Transition"`
			NoncurrentVersionTransitions []struct{} `xml:"NoncurrentVersionTransition"`
			Status                       string     `xml:"Status"`
		} `xml:"Rule"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse lifecycle XML", http.StatusBadRequest)
		return
	}

	if len(req.Rules) == 0 {
		writeS3Error(w, "InvalidArgument", "At least one rule is required", http.StatusBadRequest)
		return
	}
	notImplemented := func(what string) {
		writeS3Error(w, "NotImplemented", "Lifecycle "+what+" is not supported by this server, so the configuration was not stored", http.StatusNotImplemented)
	}
	if len(req.Rules) > 1 {
		notImplemented("configurations with more than one rule are")
		return
	}
	rule := req.Rules[0]
	if rule.Status != "Enabled" && rule.Status != "Disabled" {
		writeS3Error(w, "MalformedXML", "Rule Status must be Enabled or Disabled", http.StatusBadRequest)
		return
	}
	prefix := ""
	switch {
	case rule.Filter != nil && rule.Prefix != nil:
		writeS3Error(w, "MalformedXML", "A rule cannot have both a Prefix and a Filter", http.StatusBadRequest)
		return
	case rule.Prefix != nil:
		prefix = *rule.Prefix
	case rule.Filter != nil:
		f := rule.Filter
		switch {
		case f.Tag != nil:
			notImplemented("Tag filters are")
			return
		case f.And != nil:
			notImplemented("And filters are")
			return
		case f.ObjectSizeGreaterThan != nil || f.ObjectSizeLessThan != nil:
			notImplemented("object size filters are")
			return
		}
		if f.Prefix != nil {
			prefix = *f.Prefix
		}
	}
	switch {
	case rule.NoncurrentVersionExpiration != nil:
		notImplemented("NoncurrentVersionExpiration is")
		return
	case len(rule.Transitions) > 0 || len(rule.NoncurrentVersionTransitions) > 0:
		notImplemented("transitions are")
		return
	case rule.Expiration != nil && rule.Expiration.Date != "":
		notImplemented("expiration by Date is")
		return
	case rule.Expiration != nil && rule.Expiration.ExpiredObjectDeleteMarker != nil:
		notImplemented("ExpiredObjectDeleteMarker is")
		return
	}
	days := 0
	if rule.Expiration != nil {
		days = rule.Expiration.Days
	}
	// A rule is valid if it specifies at least one action: object expiration
	// or aborting incomplete multipart uploads (AWS allows a rule with only
	// AbortIncompleteMultipartUpload).
	if days <= 0 && rule.AbortIncompleteMultipartUpload.DaysAfterInitiation <= 0 {
		writeS3Error(w, "InvalidArgument", "A rule must specify Expiration or AbortIncompleteMultipartUpload", http.StatusBadRequest)
		return
	}

	if err := h.store.PutLifecycleRule(bucket, metadata.LifecycleRule{
		ID:                           rule.ID,
		ExpirationDays:               days,
		AbortIncompleteMultipartDays: rule.AbortIncompleteMultipartUpload.DaysAfterInitiation,
		Prefix:                       prefix,
		Status:                       rule.Status,
	}); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// GetBucketLifecycle handles GET /{bucket}?lifecycle.
func (h *BucketHandler) GetBucketLifecycle(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	rule, err := h.store.GetLifecycleRule(bucket)
	// The store answers (nil, nil) for a bucket with no rule. Checking only err
	// dereferenced that nil, so every GET ?lifecycle on such a bucket panicked
	// and the client saw the connection drop.
	if err != nil || rule == nil {
		writeS3Error(w, "NoSuchLifecycleConfiguration", "No lifecycle configuration", http.StatusNotFound)
		return
	}

	type xmlExpiration struct {
		Days int `xml:"Days"`
	}
	type xmlAbort struct {
		DaysAfterInitiation int `xml:"DaysAfterInitiation"`
	}
	type xmlFilter struct {
		Prefix string `xml:"Prefix,omitempty"`
	}
	type xmlRule struct {
		// The rule's ID was stored but never returned, so a client that
		// reads its configuration back lost the name it gave the rule.
		ID                             string         `xml:"ID,omitempty"`
		Expiration                     *xmlExpiration `xml:"Expiration,omitempty"`
		AbortIncompleteMultipartUpload *xmlAbort      `xml:"AbortIncompleteMultipartUpload,omitempty"`
		Filter                         xmlFilter      `xml:"Filter"`
		Status                         string         `xml:"Status"`
	}
	type xmlLifecycleConfig struct {
		XMLName xml.Name  `xml:"LifecycleConfiguration"`
		Xmlns   string    `xml:"xmlns,attr"`
		Rules   []xmlRule `xml:"Rule"`
	}

	xr := xmlRule{
		ID:     rule.ID,
		Filter: xmlFilter{Prefix: rule.Prefix},
		Status: rule.Status,
	}
	if rule.ExpirationDays > 0 {
		xr.Expiration = &xmlExpiration{Days: rule.ExpirationDays}
	}
	if rule.AbortIncompleteMultipartDays > 0 {
		xr.AbortIncompleteMultipartUpload = &xmlAbort{DaysAfterInitiation: rule.AbortIncompleteMultipartDays}
	}

	writeXML(w, http.StatusOK, xmlLifecycleConfig{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Rules: []xmlRule{xr},
	})
}

// DeleteBucketLifecycle handles DELETE /{bucket}?lifecycle.
func (h *BucketHandler) DeleteBucketLifecycle(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	h.store.DeleteLifecycleRule(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// PutBucketVersioning handles PUT /{bucket}?versioning.
func (h *BucketHandler) PutBucketVersioning(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	var req struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Status  string   `xml:"Status"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse versioning XML", http.StatusBadRequest)
		return
	}

	if req.Status != "Enabled" && req.Status != "Suspended" {
		writeS3Error(w, "IllegalVersioningConfigurationException", "Status must be Enabled or Suspended", http.StatusBadRequest)
		return
	}
	// Object Lock needs versioning, as S3 has it. A suspended lock bucket
	// replaced its null version in place and a plain DELETE destroyed an
	// unlocked object outright, where the owner had asked for WORM.
	if req.Status == "Suspended" {
		info, err := h.store.GetBucket(bucket)
		if err != nil {
			slog.Error("internal error", "error", err)
			writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
			return
		}
		if info.ObjectLockEnabled {
			writeS3Error(w, "InvalidBucketState", "An Object Lock configuration is present on this bucket, so the versioning state cannot be changed.", http.StatusConflict)
			return
		}
	}

	if err := h.store.SetBucketVersioning(bucket, req.Status); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// GetBucketVersioning handles GET /{bucket}?versioning.
func (h *BucketHandler) GetBucketVersioning(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	status, _ := h.store.GetBucketVersioning(bucket)

	type versioningConfig struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Xmlns   string   `xml:"xmlns,attr"`
		Status  string   `xml:"Status,omitempty"`
	}

	writeXML(w, http.StatusOK, versioningConfig{
		Xmlns:  "http://s3.amazonaws.com/doc/2006-03-01/",
		Status: status,
	})
}

// PutBucketWebsite handles PUT /{bucket}?website.
func (h *BucketHandler) PutBucketWebsite(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	var req struct {
		XMLName       xml.Name `xml:"WebsiteConfiguration"`
		IndexDocument struct {
			Suffix string `xml:"Suffix"`
		} `xml:"IndexDocument"`
		ErrorDocument struct {
			Key string `xml:"Key"`
		} `xml:"ErrorDocument"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse website XML", http.StatusBadRequest)
		return
	}

	if req.IndexDocument.Suffix == "" {
		writeS3Error(w, "InvalidArgument", "IndexDocument Suffix is required", http.StatusBadRequest)
		return
	}

	// Validate IndexDocument and ErrorDocument against path traversal
	for _, segment := range strings.Split(req.IndexDocument.Suffix, "/") {
		if segment == ".." {
			writeS3Error(w, "InvalidArgument", "IndexDocument must not contain '..' segments", http.StatusBadRequest)
			return
		}
	}
	if req.ErrorDocument.Key != "" {
		for _, segment := range strings.Split(req.ErrorDocument.Key, "/") {
			if segment == ".." {
				writeS3Error(w, "InvalidArgument", "ErrorDocument must not contain '..' segments", http.StatusBadRequest)
				return
			}
		}
	}

	if err := h.store.PutWebsiteConfig(bucket, metadata.WebsiteConfig{
		IndexDocument: req.IndexDocument.Suffix,
		ErrorDocument: req.ErrorDocument.Key,
	}); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// GetBucketWebsite handles GET /{bucket}?website.
func (h *BucketHandler) GetBucketWebsite(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	cfg, err := h.store.GetWebsiteConfig(bucket)
	if err != nil {
		writeS3Error(w, "NoSuchWebsiteConfiguration", "No website configuration", http.StatusNotFound)
		return
	}

	type xmlIndex struct {
		Suffix string `xml:"Suffix"`
	}
	type xmlError struct {
		Key string `xml:"Key,omitempty"`
	}
	type xmlWebsiteConfig struct {
		XMLName       xml.Name  `xml:"WebsiteConfiguration"`
		Xmlns         string    `xml:"xmlns,attr"`
		IndexDocument xmlIndex  `xml:"IndexDocument"`
		ErrorDocument *xmlError `xml:"ErrorDocument,omitempty"`
	}

	resp := xmlWebsiteConfig{
		Xmlns:         "http://s3.amazonaws.com/doc/2006-03-01/",
		IndexDocument: xmlIndex{Suffix: cfg.IndexDocument},
	}
	if cfg.ErrorDocument != "" {
		resp.ErrorDocument = &xmlError{Key: cfg.ErrorDocument}
	}

	writeXML(w, http.StatusOK, resp)
}

// DeleteBucketWebsite handles DELETE /{bucket}?website.
func (h *BucketHandler) DeleteBucketWebsite(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	h.store.DeleteWebsiteConfig(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// PutBucketCORS handles PUT /{bucket}?cors.
func (h *BucketHandler) PutBucketCORS(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	var req struct {
		XMLName xml.Name `xml:"CORSConfiguration"`
		Rules   []struct {
			AllowedOrigin []string `xml:"AllowedOrigin"`
			AllowedMethod []string `xml:"AllowedMethod"`
			AllowedHeader []string `xml:"AllowedHeader"`
			ExposeHeader  []string `xml:"ExposeHeader"`
			MaxAgeSeconds int      `xml:"MaxAgeSeconds"`
		} `xml:"CORSRule"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse CORS XML", http.StatusBadRequest)
		return
	}

	if len(req.Rules) == 0 {
		writeS3Error(w, "InvalidArgument", "At least one CORSRule is required", http.StatusBadRequest)
		return
	}

	var rules []metadata.CORSRule
	for _, r := range req.Rules {
		rules = append(rules, metadata.CORSRule{
			AllowedOrigins: r.AllowedOrigin,
			AllowedMethods: r.AllowedMethod,
			AllowedHeaders: r.AllowedHeader,
			ExposeHeaders:  r.ExposeHeader,
			MaxAgeSecs:     r.MaxAgeSeconds,
		})
	}

	if err := h.store.PutCORSConfig(bucket, metadata.CORSConfig{Rules: rules}); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// GetBucketCORS handles GET /{bucket}?cors.
func (h *BucketHandler) GetBucketCORS(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	// nil means the bucket has no CORS configuration. S3 answers that with
	// NoSuchCORSConfiguration, the same as a read failure, and ranging over the
	// nil would panic.
	cfg, err := h.store.GetCORSConfig(bucket)
	if err != nil || cfg == nil {
		writeS3Error(w, "NoSuchCORSConfiguration", "No CORS configuration", http.StatusNotFound)
		return
	}

	type xmlCORSRule struct {
		AllowedOrigin []string `xml:"AllowedOrigin"`
		AllowedMethod []string `xml:"AllowedMethod"`
		AllowedHeader []string `xml:"AllowedHeader,omitempty"`
		ExposeHeader  []string `xml:"ExposeHeader,omitempty"`
		MaxAgeSeconds int      `xml:"MaxAgeSeconds,omitempty"`
	}
	type xmlCORSConfig struct {
		XMLName xml.Name      `xml:"CORSConfiguration"`
		Xmlns   string        `xml:"xmlns,attr"`
		Rules   []xmlCORSRule `xml:"CORSRule"`
	}

	var rules []xmlCORSRule
	for _, r := range cfg.Rules {
		rules = append(rules, xmlCORSRule{
			AllowedOrigin: r.AllowedOrigins,
			AllowedMethod: r.AllowedMethods,
			AllowedHeader: r.AllowedHeaders,
			ExposeHeader:  r.ExposeHeaders,
			MaxAgeSeconds: r.MaxAgeSecs,
		})
	}

	writeXML(w, http.StatusOK, xmlCORSConfig{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Rules: rules,
	})
}

// DeleteBucketCORS handles DELETE /{bucket}?cors.
func (h *BucketHandler) DeleteBucketCORS(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	h.store.DeleteCORSConfig(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// PutBucketNotification handles PUT /{bucket}?notification.
func (h *BucketHandler) PutBucketNotification(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	type xmlFilterRule struct {
		Name  string `xml:"Name"`
		Value string `xml:"Value"`
	}
	type xmlS3Key struct {
		FilterRules []xmlFilterRule `xml:"FilterRule"`
	}
	type xmlFilter struct {
		S3Key xmlS3Key `xml:"S3Key"`
	}
	type xmlTopicConfig struct {
		ID     string    `xml:"Id"`
		Topic  string    `xml:"Topic"`
		Events []string  `xml:"Event"`
		Filter xmlFilter `xml:"Filter"`
	}
	type xmlNotificationConfig struct {
		XMLName xml.Name         `xml:"NotificationConfiguration"`
		Topics  []xmlTopicConfig `xml:"TopicConfiguration"`
	}

	var req xmlNotificationConfig
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse notification configuration", http.StatusBadRequest)
		return
	}

	cfg := metadata.BucketNotificationConfig{}
	for _, tc := range req.Topics {
		if tc.Topic == "" {
			writeS3Error(w, "InvalidArgument", "Topic (endpoint URL) is required", http.StatusBadRequest)
			return
		}
		if err := validateEndpointURL(tc.Topic, h.allowPrivateWebhooks); err != nil {
			writeS3Error(w, "InvalidArgument", fmt.Sprintf("Invalid endpoint URL: %v", err), http.StatusBadRequest)
			return
		}
		var filters []metadata.NotificationFilterRule
		for _, fr := range tc.Filter.S3Key.FilterRules {
			filters = append(filters, metadata.NotificationFilterRule{Name: fr.Name, Value: fr.Value})
		}
		id := tc.ID
		if id == "" {
			id = generateVersionID()[:8]
		}
		cfg.Webhooks = append(cfg.Webhooks, metadata.NotificationEndpointConfig{
			ID:       id,
			Endpoint: tc.Topic,
			Events:   tc.Events,
			Filters:  filters,
		})
	}

	if err := h.store.PutNotificationConfig(bucket, cfg); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// GetBucketNotification handles GET /{bucket}?notification.
func (h *BucketHandler) GetBucketNotification(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	cfg, err := h.store.GetNotificationConfig(bucket)
	if err != nil {
		// No config — return empty notification configuration
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><NotificationConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></NotificationConfiguration>`))
		return
	}

	type xmlFilterRule struct {
		XMLName xml.Name `xml:"FilterRule"`
		Name    string   `xml:"Name"`
		Value   string   `xml:"Value"`
	}
	type xmlS3Key struct {
		XMLName     xml.Name        `xml:"S3Key"`
		FilterRules []xmlFilterRule `xml:"FilterRule"`
	}
	type xmlFilter struct {
		XMLName xml.Name `xml:"Filter"`
		S3Key   xmlS3Key `xml:"S3Key"`
	}
	type xmlTopicConfig struct {
		XMLName xml.Name   `xml:"TopicConfiguration"`
		ID      string     `xml:"Id"`
		Topic   string     `xml:"Topic"`
		Events  []string   `xml:"Event"`
		Filter  *xmlFilter `xml:"Filter,omitempty"`
	}
	type xmlNotificationConfig struct {
		XMLName xml.Name         `xml:"NotificationConfiguration"`
		Xmlns   string           `xml:"xmlns,attr"`
		Topics  []xmlTopicConfig `xml:"TopicConfiguration"`
	}

	resp := xmlNotificationConfig{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
	}
	for _, wh := range cfg.Webhooks {
		tc := xmlTopicConfig{
			ID:     wh.ID,
			Topic:  wh.Endpoint,
			Events: wh.Events,
		}
		if len(wh.Filters) > 0 {
			filter := &xmlFilter{}
			for _, f := range wh.Filters {
				filter.S3Key.FilterRules = append(filter.S3Key.FilterRules, xmlFilterRule{Name: f.Name, Value: f.Value})
			}
			tc.Filter = filter
		}
		resp.Topics = append(resp.Topics, tc)
	}

	writeXML(w, http.StatusOK, resp)
}

// DeleteBucketNotification handles DELETE /{bucket}?notification.
func (h *BucketHandler) DeleteBucketNotification(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	h.store.DeleteNotificationConfig(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// PutBucketEncryption handles PUT /{bucket}?encryption.
func (h *BucketHandler) PutBucketEncryption(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	var req struct {
		XMLName xml.Name `xml:"ServerSideEncryptionConfiguration"`
		Rules   []struct {
			DefaultEncryption struct {
				SSEAlgorithm string `xml:"SSEAlgorithm"`
				KMSKeyID     string `xml:"KMSMasterKeyID"`
			} `xml:"ApplyServerSideEncryptionByDefault"`
		} `xml:"Rule"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse encryption XML", http.StatusBadRequest)
		return
	}
	if len(req.Rules) == 0 {
		writeS3Error(w, "InvalidArgument", "At least one rule is required", http.StatusBadRequest)
		return
	}
	rule := req.Rules[0]
	// Refuse an algorithm this server cannot honour. In per-bucket mode the only
	// thing that encrypts an object is a per-bucket AES256 key, and asking for
	// SSE-KMS used to be accepted and then quietly ignored: the bucket reported
	// aws:kms while every object in it, and every replica, was written in the
	// clear. Saying no is the only answer that does not lie about the data.
	if h.perBucketMode && rule.DefaultEncryption.SSEAlgorithm != "AES256" {
		writeS3Error(w, "InvalidArgument",
			"this server manages encryption keys per bucket, which supports SSEAlgorithm AES256 only. "+
				"Set encryption.kms in the server config to use SSE-KMS.",
			http.StatusBadRequest)
		return
	}
	// The bucket's data keys live in this same record. Writing a fresh record
	// dropped them, so sending this request again to a bucket that was already
	// encrypted, as Terraform and other config tools do on every apply,
	// replaced its key with a new one and left every object encrypted before
	// that permanently unreadable. The key material is carried over, so the
	// call only changes what it names.
	//
	// The read and the write hold the bucket's key lock, and on a cluster the
	// read comes after catching up with the leader. Otherwise a rotate that
	// committed between them, here or through another node, was written over
	// with the older record and its new key, which objects were already sealed
	// with, was gone.
	next := metadata.BucketEncryptionConfig{
		SSEAlgorithm: rule.DefaultEncryption.SSEAlgorithm,
		KMSKeyID:     rule.DefaultEncryption.KMSKeyID,
	}
	unlockKeys := bucketcrypto.LockKeys(bucket)
	if !h.catchUpKeys(w) {
		unlockKeys()
		return
	}
	if prev, err := h.store.GetEncryptionConfig(bucket); err == nil && prev != nil {
		next.KeyVersion = prev.KeyVersion
		next.WrappedDEKs = prev.WrappedDEKs
	}
	err := h.store.PutEncryptionConfig(bucket, next)
	unlockKeys()
	if err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	// Provision a per-bucket data key (generate + wrap + store) the first time a
	// bucket opts into SSE-S3, when a master key is configured. Idempotent.
	if h.keyMgr != nil && rule.DefaultEncryption.SSEAlgorithm == "AES256" {
		if err := h.keyMgr.EnableBucket(bucket); err != nil {
			slog.Error("provision per-bucket key", "bucket", bucket, "error", err)
			writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
			return
		}
	}
	// Do not report success until the rest of the cluster knows. Every node picks
	// how to store an object from its own copy of this config, so a node that has
	// not applied it yet writes the bucket's objects in the clear and they stay
	// that way. The first object written after this call is the one that raced,
	// and it only takes one unencrypted replica to undo the point of the setting.
	if h.clusterConverge != nil {
		if lagging := h.clusterConverge(); len(lagging) > 0 {
			// These nodes never confirmed. They are serving nothing while they are
			// out of contact and replay the log before they serve anything again,
			// so this is reported rather than failed.
			slog.Warn("bucket encryption enabled before every node confirmed it",
				"bucket", bucket, "unconfirmed", lagging)
		}
	}
	w.WriteHeader(http.StatusOK)
}

// catchUpKeys brings a cluster node up to the leader before its encryption
// record is read and written back, and answers 503 when it cannot. It does
// nothing on a single node.
func (h *BucketHandler) catchUpKeys(w http.ResponseWriter) bool {
	if b, ok := h.store.(interface{ ReadBarrier() error }); ok {
		if err := b.ReadBarrier(); err != nil {
			slog.Warn("s3: could not catch up with the cluster before an encryption change", "error", err)
			writeS3Error(w, "ServiceUnavailable", "The encryption configuration could not be read, please retry", http.StatusServiceUnavailable)
			return false
		}
	}
	return true
}

// GetBucketEncryption handles GET /{bucket}?encryption.
func (h *BucketHandler) GetBucketEncryption(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	cfg, err := h.store.GetEncryptionConfig(bucket)
	// A record with no algorithm is one whose default encryption was removed
	// while its keys were kept for the objects already encrypted.
	if err != nil || cfg == nil || cfg.SSEAlgorithm == "" {
		writeS3Error(w, "ServerSideEncryptionConfigurationNotFoundError", "No encryption configuration", http.StatusNotFound)
		return
	}
	type xmlDefault struct {
		SSEAlgorithm string `xml:"SSEAlgorithm"`
		KMSKeyID     string `xml:"KMSMasterKeyID,omitempty"`
	}
	type xmlRule struct {
		DefaultEncryption xmlDefault `xml:"ApplyServerSideEncryptionByDefault"`
	}
	type xmlSSEConfig struct {
		XMLName xml.Name  `xml:"ServerSideEncryptionConfiguration"`
		Xmlns   string    `xml:"xmlns,attr"`
		Rules   []xmlRule `xml:"Rule"`
	}
	writeXML(w, http.StatusOK, xmlSSEConfig{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Rules: []xmlRule{{
			DefaultEncryption: xmlDefault{SSEAlgorithm: cfg.SSEAlgorithm, KMSKeyID: cfg.KMSKeyID},
		}},
	})
}

// DeleteBucketEncryption handles DELETE /{bucket}?encryption.
func (h *BucketHandler) DeleteBucketEncryption(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	// Removing the default encryption stops new objects being encrypted. It must
	// not remove the keys the existing objects were encrypted with: deleting the
	// whole record did, so this call crypto-shredded the bucket. On AWS the
	// objects stay readable, and here too the keys are kept with the algorithm
	// cleared. Destroying them is the explicit crypto-shred operation.
	//
	// Under the bucket's key lock, after catching up, for the same reason as
	// PutBucketEncryption: a key provisioned or rotated between the read and
	// the write was dropped with the record written back, or deleted with it.
	defer bucketcrypto.LockKeys(bucket)()
	if !h.catchUpKeys(w) {
		return
	}
	cfg, err := h.store.GetEncryptionConfig(bucket)
	if err == nil && cfg != nil && len(cfg.WrappedDEKs) > 0 {
		cfg.SSEAlgorithm = ""
		cfg.KMSKeyID = ""
		if err := h.store.PutEncryptionConfig(bucket, *cfg); err != nil {
			slog.Error("internal error", "error", err)
			writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := h.store.DeleteEncryptionConfig(bucket); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// PutPublicAccessBlock handles PUT /{bucket}?publicAccessBlock.
func (h *BucketHandler) PutPublicAccessBlock(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	var req struct {
		XMLName               xml.Name `xml:"PublicAccessBlockConfiguration"`
		BlockPublicAcls       bool     `xml:"BlockPublicAcls"`
		IgnorePublicAcls      bool     `xml:"IgnorePublicAcls"`
		BlockPublicPolicy     bool     `xml:"BlockPublicPolicy"`
		RestrictPublicBuckets bool     `xml:"RestrictPublicBuckets"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse public access block XML", http.StatusBadRequest)
		return
	}
	if err := h.store.PutPublicAccessBlock(bucket, metadata.PublicAccessBlockConfig{
		BlockPublicAcls:       req.BlockPublicAcls,
		IgnorePublicAcls:      req.IgnorePublicAcls,
		BlockPublicPolicy:     req.BlockPublicPolicy,
		RestrictPublicBuckets: req.RestrictPublicBuckets,
	}); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// GetPublicAccessBlock handles GET /{bucket}?publicAccessBlock.
func (h *BucketHandler) GetPublicAccessBlock(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	cfg, err := h.store.GetPublicAccessBlock(bucket)
	if err != nil {
		writeS3Error(w, "NoSuchPublicAccessBlockConfiguration", "No public access block configuration", http.StatusNotFound)
		return
	}
	type xmlPAB struct {
		XMLName               xml.Name `xml:"PublicAccessBlockConfiguration"`
		Xmlns                 string   `xml:"xmlns,attr"`
		BlockPublicAcls       bool     `xml:"BlockPublicAcls"`
		IgnorePublicAcls      bool     `xml:"IgnorePublicAcls"`
		BlockPublicPolicy     bool     `xml:"BlockPublicPolicy"`
		RestrictPublicBuckets bool     `xml:"RestrictPublicBuckets"`
	}
	writeXML(w, http.StatusOK, xmlPAB{
		Xmlns:                 "http://s3.amazonaws.com/doc/2006-03-01/",
		BlockPublicAcls:       cfg.BlockPublicAcls,
		IgnorePublicAcls:      cfg.IgnorePublicAcls,
		BlockPublicPolicy:     cfg.BlockPublicPolicy,
		RestrictPublicBuckets: cfg.RestrictPublicBuckets,
	})
}

// DeletePublicAccessBlock handles DELETE /{bucket}?publicAccessBlock.
func (h *BucketHandler) DeletePublicAccessBlock(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	h.store.DeletePublicAccessBlock(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// PutBucketLogging handles PUT /{bucket}?logging.
func (h *BucketHandler) PutBucketLogging(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	var req struct {
		XMLName        xml.Name `xml:"BucketLoggingStatus"`
		LoggingEnabled *struct {
			TargetBucket string `xml:"TargetBucket"`
			TargetPrefix string `xml:"TargetPrefix"`
		} `xml:"LoggingEnabled"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeS3Error(w, "MalformedXML", "Could not parse logging XML", http.StatusBadRequest)
		return
	}
	if req.LoggingEnabled == nil {
		// Disable logging
		h.store.DeleteLoggingConfig(bucket)
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := h.store.PutLoggingConfig(bucket, metadata.BucketLoggingConfig{
		TargetBucket: req.LoggingEnabled.TargetBucket,
		TargetPrefix: req.LoggingEnabled.TargetPrefix,
	}); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// GetBucketLogging handles GET /{bucket}?logging.
func (h *BucketHandler) GetBucketLogging(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	cfg, err := h.store.GetLoggingConfig(bucket)
	if err != nil {
		// No logging config — return empty BucketLoggingStatus
		type xmlLoggingStatus struct {
			XMLName xml.Name `xml:"BucketLoggingStatus"`
			Xmlns   string   `xml:"xmlns,attr"`
		}
		writeXML(w, http.StatusOK, xmlLoggingStatus{
			Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		})
		return
	}
	type xmlLoggingEnabled struct {
		TargetBucket string `xml:"TargetBucket"`
		TargetPrefix string `xml:"TargetPrefix,omitempty"`
	}
	type xmlLoggingStatus struct {
		XMLName        xml.Name          `xml:"BucketLoggingStatus"`
		Xmlns          string            `xml:"xmlns,attr"`
		LoggingEnabled xmlLoggingEnabled `xml:"LoggingEnabled"`
	}
	writeXML(w, http.StatusOK, xmlLoggingStatus{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		LoggingEnabled: xmlLoggingEnabled{
			TargetBucket: cfg.TargetBucket,
			TargetPrefix: cfg.TargetPrefix,
		},
	})
}

func isValidBucketName(name string) bool {
	return ValidateBucketName(name) == nil
}

// ValidateBucketName checks a bucket name against the S3 naming rules and says
// which rule it broke, so callers outside the S3 API (the startup bucket
// bootstrap, issue #45) can report something more useful than "invalid".
func ValidateBucketName(name string) error {
	if len(name) < 3 || len(name) > 63 {
		return fmt.Errorf("must be between 3 and 63 characters long")
	}
	// Must start and end with letter or digit
	first, last := name[0], name[len(name)-1]
	if !isAlphaNum(first) || !isAlphaNum(last) {
		return fmt.Errorf("must start and end with a lowercase letter or digit")
	}
	// No consecutive dots, no ".." path traversal
	prev := byte(0)
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.') {
			return fmt.Errorf("may only contain lowercase letters, digits, hyphens and dots")
		}
		if c == '.' && prev == '.' {
			return fmt.Errorf("must not contain consecutive dots")
		}
		prev = c
	}
	return nil
}

func isAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// PutBucketLambda handles PUT /{bucket}?lambda — set lambda trigger configuration.
func (h *BucketHandler) PutBucketLambda(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	var cfg metadata.BucketLambdaConfig
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&cfg); err != nil {
		writeS3Error(w, "MalformedJSON", "Could not parse lambda configuration", http.StatusBadRequest)
		return
	}

	for i, t := range cfg.Triggers {
		if t.FunctionURL == "" {
			writeS3Error(w, "InvalidArgument", "function_url is required", http.StatusBadRequest)
			return
		}
		if err := validateEndpointURL(t.FunctionURL, h.allowPrivateLambda); err != nil {
			writeS3Error(w, "InvalidArgument", fmt.Sprintf("Invalid function URL: %v", err), http.StatusBadRequest)
			return
		}
		if len(t.Events) == 0 {
			writeS3Error(w, "InvalidArgument", "events is required", http.StatusBadRequest)
			return
		}
		// The function's response is written to OutputBucket by the server
		// itself, with no IAM check, no object lock and no quota. Naming any
		// bucket used to be accepted, so a caller who could configure a trigger
		// on their own bucket could overwrite objects in anyone's. The output now
		// stays in the bucket the trigger belongs to.
		if t.OutputBucket != "" && t.OutputBucket != bucket {
			writeS3Error(w, "InvalidArgument", "output_bucket must be this bucket", http.StatusBadRequest)
			return
		}
		if t.ID == "" {
			cfg.Triggers[i].ID = generateVersionID()[:8]
		}
	}

	if err := h.store.PutLambdaConfig(bucket, cfg); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// GetBucketLambda handles GET /{bucket}?lambda — get lambda trigger configuration.
func (h *BucketHandler) GetBucketLambda(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	cfg, err := h.store.GetLambdaConfig(bucket)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"triggers":[]}`))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(cfg)
}

// DeleteBucketLambda handles DELETE /{bucket}?lambda — remove lambda trigger configuration.
func (h *BucketHandler) DeleteBucketLambda(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}

	h.store.DeleteLambdaConfig(bucket)
	w.WriteHeader(http.StatusNoContent)
}

// GetBucketLocation handles GET /{bucket}?location.
func (h *BucketHandler) GetBucketLocation(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	type locationResult struct {
		XMLName  xml.Name `xml:"LocationConstraint"`
		Xmlns    string   `xml:"xmlns,attr"`
		Location string   `xml:",chardata"`
	}
	writeXML(w, http.StatusOK, locationResult{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Location: "us-east-1",
	})
}

// PutBucketTagging handles PUT /{bucket}?tagging.
func (h *BucketHandler) PutBucketTagging(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeS3Error(w, "MalformedXML", "Could not read request body", http.StatusBadRequest)
		return
	}
	var req taggingRequest
	if err := xml.Unmarshal(body, &req); err != nil {
		writeS3Error(w, "MalformedXML", "Invalid tagging XML", http.StatusBadRequest)
		return
	}
	tags := make(map[string]string)
	for _, t := range req.TagSet.Tags {
		tags[t.Key] = t.Value
	}
	if err := h.store.PutBucketTags(bucket, tags); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetBucketTagging handles GET /{bucket}?tagging.
func (h *BucketHandler) GetBucketTagging(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	tags, err := h.store.GetBucketTags(bucket)
	if err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	// A bucket with no tags answers NoSuchTagSet, as AWS does, not an empty set.
	if len(tags) == 0 {
		writeS3Error(w, "NoSuchTagSet", "The TagSet does not exist", http.StatusNotFound)
		return
	}
	resp := taggingResponse{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
	}
	resp.TagSet.Tags = sortedTags(tags)
	writeXML(w, http.StatusOK, resp)
}

// DeleteBucketTagging handles DELETE /{bucket}?tagging.
func (h *BucketHandler) DeleteBucketTagging(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	if err := h.store.DeleteBucketTags(bucket); err != nil {
		slog.Error("internal error", "error", err)
		writeS3Error(w, "InternalError", "An internal error occurred", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetBucketACL handles GET /{bucket}?acl.
func (h *BucketHandler) GetBucketACL(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	type grantee struct {
		XMLName     xml.Name `xml:"Grantee"`
		XMLNS       string   `xml:"xmlns:xsi,attr"`
		Type        string   `xml:"xsi:type,attr"`
		ID          string   `xml:"ID"`
		DisplayName string   `xml:"DisplayName"`
	}
	type grant struct {
		Grantee    grantee `xml:"Grantee"`
		Permission string  `xml:"Permission"`
	}
	type aclResult struct {
		XMLName xml.Name `xml:"AccessControlPolicy"`
		Xmlns   string   `xml:"xmlns,attr"`
		Owner   xmlOwner `xml:"Owner"`
		ACL     []grant  `xml:"AccessControlList>Grant"`
	}
	resp := aclResult{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Owner: xmlOwner{ID: "vaults3", DisplayName: "VaultS3"},
		ACL: []grant{{
			Grantee:    grantee{XMLNS: "http://www.w3.org/2001/XMLSchema-instance", Type: "CanonicalUser", ID: "vaults3", DisplayName: "VaultS3"},
			Permission: "FULL_CONTROL",
		}},
	}
	// Add public read grant if any part of the bucket is public. This is a
	// display-only summary, not an access decision: a policy scoped to one
	// prefix still shows the grant, and reads are authorized per object.
	if h.store.HasPublicReadPolicy(bucket) {
		resp.ACL = append(resp.ACL, grant{
			Grantee:    grantee{XMLNS: "http://www.w3.org/2001/XMLSchema-instance", Type: "Group", ID: "http://acs.amazonaws.com/groups/global/AllUsers"},
			Permission: "READ",
		})
	}
	writeXML(w, http.StatusOK, resp)
}

// PutBucketACL handles PUT /{bucket}?acl — accepts but is a no-op (VaultS3 uses policies).
func (h *BucketHandler) PutBucketACL(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeS3Error(w, "NoSuchBucket", "Bucket does not exist", http.StatusNotFound)
		return
	}
	// Consume and discard the body
	io.Copy(io.Discard, r.Body)
	w.WriteHeader(http.StatusOK)
}

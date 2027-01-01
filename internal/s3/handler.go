package s3

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketcrypto"
	"github.com/Kodiqa-Solutions/VaultS3/internal/iam"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metrics"
	"github.com/Kodiqa-Solutions/VaultS3/internal/middleware"
	"github.com/Kodiqa-Solutions/VaultS3/internal/ratelimit"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// ActivityFunc is a callback for recording S3 activity.
type ActivityFunc func(method, bucket, key string, status int, size int64, clientIP string)

// AuditFunc is a callback for recording audit trail entries.
type AuditFunc func(principal, userID, action, resource, effect, sourceIP string, statusCode int)

// NotificationFunc is called after object mutations to trigger event notifications.
type NotificationFunc func(eventType, bucket, key string, size int64, etag, versionID string)

// ReplicationFunc is called after object mutations to enqueue replication events.
type ReplicationFunc func(eventType, bucket, key string, size int64, etag, versionID string)

// ScanFunc is called after object uploads to trigger virus scanning.
type ScanFunc func(bucket, key string, size int64, versionID, etag string)

// SearchUpdateFunc is called after object mutations to update the search index.
type SearchUpdateFunc func(eventType, bucket, key string)

// LambdaFunc is called after object mutations to trigger lambda functions.
type LambdaFunc func(eventType, bucket, key string, size int64, etag, versionID string)

// ClusterProxyFunc checks if a request should be forwarded to another node.
// Returns true if the request was proxied (caller should return immediately).
type ClusterProxyFunc func(w http.ResponseWriter, r *http.Request, bucket, key string) bool

// DataHolderFallbackFunc re-routes a read whose metadata is on this node but whose
// data is not, to a cluster peer that holds the object's bytes. It reports whether
// a peer served the read, and whether any holder was unreachable — an object whose
// holder is restarting is temporarily unavailable rather than absent, and the two
// deserve different answers.
type DataHolderFallbackFunc func(w http.ResponseWriter, r *http.Request, bucket, key string) (served, unreachable bool)

// Handler routes incoming S3 API requests to the appropriate handler.
type Handler struct {
	store               metadata.StoreAPI
	engine              storage.Engine
	auth                *Authenticator
	buckets             *BucketHandler
	objects             *ObjectHandler
	encryptionEnabled   bool
	domain              string // base domain for virtual-hosted style URLs
	metrics             *metrics.Collector
	onActivity          ActivityFunc
	onAudit             AuditFunc
	onNotification      NotificationFunc
	onReplication       ReplicationFunc
	onScan              ScanFunc
	onSearchUpdate      SearchUpdateFunc
	onLambda            LambdaFunc
	rateLimiter         *ratelimit.Limiter
	accessUpdater       *metadata.AccessUpdater
	replicationPeerKeys map[string]bool
	clusterProxy        ClusterProxyFunc
	writable            *atomic.Bool // node drain gate; nil ⇒ always writable
}

// SetWritableFlag wires the shared node-local write gate. When it holds false the
// node is draining and rejects S3 object writes (used to evacuate a cluster
// member); reads are unaffected.
func (h *Handler) SetWritableFlag(w *atomic.Bool) { h.writable = w }

func NewHandler(store metadata.StoreAPI, engine storage.Engine, auth *Authenticator, encryptionEnabled bool, domain string, mc *metrics.Collector) *Handler {
	h := &Handler{
		store:             store,
		engine:            engine,
		auth:              auth,
		encryptionEnabled: encryptionEnabled,
		domain:            domain,
		metrics:           mc,
	}
	h.buckets = &BucketHandler{store: store, engine: engine}
	h.objects = &ObjectHandler{auth: auth, store: store, mpStore: store, engine: engine, encryptionEnabled: encryptionEnabled}
	return h
}

// SetDurabilityDefaults records the server-wide erasure and replica settings, so
// GET ?durability can report what a bucket without its own override actually gets
// (issue #39).
func (h *Handler) SetDurabilityDefaults(erasure bool, replicas int) {
	h.buckets.defaultErasure = erasure
	h.buckets.defaultReplicas = replicas
}

// SetLocalMultipartStore points in-progress multipart upload metadata at the
// node-local store instead of the Raft-replicated one. In a cluster every
// request for an object routes to the same owner node and its part data is
// already local, so keeping the metadata local removes the read-after-write lag
// that caused 404 NoSuchUpload under concurrent part uploads (issue #32). No-op
// meaning on a single node (local == replicated store).
func (h *Handler) SetLocalMultipartStore(local metadata.StoreAPI) {
	if local != nil {
		h.objects.mpStore = local
	}
}

// SetReplicaReaper wires the cluster hook that removes a deleted object's data
// file from other nodes (issue #34 layer 2, extended to every delete path by
// issue #47). versionID is empty for a plain object. No-op single-node.
func (h *Handler) SetReplicaReaper(fn func(bucket, key, versionID string)) {
	h.objects.reapReplicas = fn
}

// SetReplicaReaperBatch wires the multi-key form of the reaper, used by the
// multi-object delete so a thousand-key batch costs one request per peer instead
// of one per peer per key (issue #47). Falls back to the single-key reaper when
// unset. No-op single-node.
func (h *Handler) SetReplicaReaperBatch(fn func(bucket string, keys []string)) {
	h.objects.reapReplicasBatch = fn
}

// SetMultipartHolderFallback wires the cluster hook that forwards a request for
// an upload this node does not have to the node that does, so an upload stranded
// by a ring change stays abortable instead of becoming a permanent phantom
// (issue #47 bug B). No-op single-node.
func (h *Handler) SetMultipartHolderFallback(fn func(w http.ResponseWriter, r *http.Request, uploadID string) bool) {
	h.objects.multipartHolder = fn
}

// SetMultipartPeerLister wires the cluster hook that collects the other nodes'
// in-progress uploads for a bucket, so ListMultipartUploads reports all of them
// rather than only the ~1/N whose key hashes to the listing node (issue #47 bug
// B). No-op single-node.
func (h *Handler) SetMultipartPeerLister(fn func(bucket string) []metadata.MultipartUpload) {
	h.objects.multipartPeers = fn
}

// SetCopyIndex wires the node-local record of which object each local data
// file holds (cluster only).
func (h *Handler) SetCopyIndex(c *metadata.CopyIndex) {
	h.objects.copies = c
}

// SetPlacementReplicator wires the cluster hook that copies a just-written
// object's data to the other nodes in its replica set (issue #37, replica_count
// > 1). No-op single-node / replica_count 1.
func (h *Handler) SetPlacementReplicator(fn func(bucket, key, versionID, etag string, size int64)) {
	h.objects.replicatePlacement = fn
}

// NoteWritten notes which object a data file written outside this package holds.
func (h *Handler) NoteWritten(bucket, key, versionID, etag string) {
	if h.objects.copies.Working() {
		h.objects.copies.Record(bucket, key, versionID, etag, storage.LocalCopySize(h.objects.engine, bucket, key, versionID))
	}
}

// ReplicatePlacement copies an object just written on this node to the others
// of its replica set, for a writer outside this package (the dashboard).
func (h *Handler) ReplicatePlacement(bucket, key, versionID, etag string, size int64) {
	if h.objects.replicatePlacement != nil {
		h.objects.replicatePlacement(bucket, key, versionID, etag, size)
	}
}

// SetKeyManager wires the per-bucket encryption key manager (may be nil).
// SetClusterConverge wires a wait that blocks until the rest of the cluster has
// applied everything this node has. Enabling bucket encryption uses it: a node
// that has not applied that config yet stores the bucket's objects in the clear,
// so the change waits for the cluster rather than leaving every later write to
// defend against a stale view. The wait returns the peers that did not confirm.
func (h *Handler) SetClusterConverge(fn func() []string) {
	h.buckets.clusterConverge = fn
}

// SetPerBucketMode records that encryption is configured per bucket rather than
// server-wide, which is the only mode in which a bucket can be unencrypted while
// the server has encryption on.
func (h *Handler) SetPerBucketMode(on bool) {
	h.objects.perBucketMode = on
	h.buckets.perBucketMode = on
}

// SetPrivateEndpoints passes the operator's choice to let webhooks and lambda
// functions reach private addresses down to the configuration endpoints.
func (h *Handler) SetPrivateEndpoints(webhooks, lambda bool) {
	h.buckets.allowPrivateWebhooks = webhooks
	h.buckets.allowPrivateLambda = lambda
}

// SetSealProbe gives GET and HEAD a way to read from the stored blob whether an
// object is really encrypted, so the SSE header describes the object and not
// only the bucket's current setting.
func (h *Handler) SetSealProbe(fn func(bucket, key, versionID string) (sealed, known bool)) {
	h.objects.sealProbe = fn
}

func (h *Handler) SetKeyManager(m *bucketcrypto.Manager) {
	h.buckets.keyMgr = m
	// The object handler needs it too, to answer whether a bucket really is
	// encrypted before claiming so in a response header (issue #53).
	h.objects.keyMgr = m
}

// SetActivityFunc sets the callback for recording S3 activity.
func (h *Handler) SetActivityFunc(fn ActivityFunc) {
	h.onActivity = fn
}

// SetAuditFunc sets the callback for recording audit trail entries.
func (h *Handler) SetAuditFunc(fn AuditFunc) {
	h.onAudit = fn
}

// SetNotificationFunc sets the callback for S3 event notifications.
func (h *Handler) SetNotificationFunc(fn NotificationFunc) {
	h.onNotification = fn
	h.objects.onNotification = fn
}

// SetReplicationFunc sets the callback for replication event enqueueing.
func (h *Handler) SetReplicationFunc(fn ReplicationFunc) {
	h.onReplication = fn
	h.objects.onReplication = fn
}

// SetColdRestorer sets what RestoreObject calls to move an object back from
// the cold tier.
func (h *Handler) SetColdRestorer(fn func(bucket, key string) error) {
	h.objects.coldRestorer = fn
}

// SetStoredUsageQuota holds bucket quotas to the stored usage the metadata
// records, the same on every node, instead of this node's disk. For a
// cluster.
func (h *Handler) SetStoredUsageQuota(on bool) {
	h.buckets.storedUsage = on
	h.objects.storedUsage = on
}

// SetColdPath sets where an object's file is in the cold tier, so an
// overwrite of a cold object gives its size back to the bucket quota.
func (h *Handler) SetColdPath(fn func(bucket, key string) string) {
	h.objects.coldPath = fn
}

// SetScanFunc sets the callback for virus scanning after uploads.
func (h *Handler) SetScanFunc(fn ScanFunc) {
	h.onScan = fn
	h.objects.onScan = fn
}

// SetRateLimiter sets the rate limiter for the S3 handler.
func (h *Handler) SetRateLimiter(rl *ratelimit.Limiter) {
	h.rateLimiter = rl
}

// SetSearchUpdateFunc sets the callback for search index updates.
func (h *Handler) SetSearchUpdateFunc(fn SearchUpdateFunc) {
	h.onSearchUpdate = fn
	h.objects.onSearchUpdate = fn
}

// SetLambdaFunc sets the callback for lambda function triggers.
func (h *Handler) SetLambdaFunc(fn LambdaFunc) {
	h.onLambda = fn
	h.objects.onLambda = fn
}

// SetReplicationPeerKeys sets the access keys of configured replication peers.
func (h *Handler) SetReplicationPeerKeys(keys []string) {
	h.replicationPeerKeys = make(map[string]bool)
	for _, k := range keys {
		h.replicationPeerKeys[k] = true
	}
}

// isReplicationPeer checks if an access key belongs to a configured replication peer.
func (h *Handler) isReplicationPeer(accessKey string) bool {
	if h.replicationPeerKeys == nil {
		return false
	}
	return h.replicationPeerKeys[accessKey]
}

// SetClusterProxy sets the function used to proxy requests to other cluster nodes.
func (h *Handler) SetClusterProxy(fn ClusterProxyFunc) {
	h.clusterProxy = fn
}

// SetBeforeDelete wires the look at a record about to be deleted.
func (h *Handler) SetBeforeDelete(fn func(metadata.ObjectMeta)) { h.objects.beforeDelete = fn }

// SetCopyFetcher wires the read of a copy source's data from another node.
func (h *Handler) SetCopyFetcher(fn FetchCopyFunc) { h.objects.fetchCopy = fn }

// SetDataHolderFallback wires the last-resort read route for a cluster node that
// holds an object's metadata but not (yet) its data. See ForwardToDataHolder.
// No-op single-node.
func (h *Handler) SetDataHolderFallback(fn DataHolderFallbackFunc) {
	h.objects.dataHolderFallback = fn
}

// SetAccessUpdater sets the batched access updater.
func (h *Handler) SetAccessUpdater(u *metadata.AccessUpdater) {
	h.accessUpdater = u
	h.objects.accessUpdater = u
}

// statusWriter wraps ResponseWriter to capture the status code.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the connection (write
// deadlines, flushing). Without it S3 Select's write deadline was never set,
// so two slow readers held both Select slots for good.
func (sw *statusWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

// isSignedRequest reports a request that carries a signature, in the header
// or as a presigned URL.
func isSignedRequest(r *http.Request) bool {
	return r.Header.Get("Authorization") != "" || r.URL.Query().Has("X-Amz-Signature")
}

// writesObjects reports a request that writes or deletes object data here: a
// write to a key, a header-signed form upload to the bucket, or a
// multi-object delete. The drain gate refuses these. Only keyed requests were
// refused, so a draining node still stored form uploads and ran
// DeleteObjects. A presigned POST is gated in servePolicyPost instead, once
// it is known whether this node stores it or forwards it to the key's holder,
// as a PutObject to a key held elsewhere is forwarded.
func writesObjects(r *http.Request, bucket, key string) bool {
	switch r.Method {
	case http.MethodPut, http.MethodDelete:
		return key != ""
	case http.MethodPost:
		if key == "" && isPolicyPost(r, bucket, key) {
			return false
		}
		return key != "" || isFormPost(r) || r.URL.Query().Has("delete")
	}
	return false
}

// draining reports whether this node is being drained and takes no writes.
func (h *Handler) draining() bool {
	return h.writable != nil && !h.writable.Load()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Parse bucket and key — support both path-style and virtual-hosted style
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key := h.parseRequest(r.Host, path)

	slog.Debug("S3 request", "method", r.Method, "bucket", bucket, "key", key)

	// The server wraps every route in the dashboard's security headers, whose
	// policy (default-src 'self') let an uploaded HTML object load another
	// object as its script and run as the dashboard. User content gets its own
	// policy below (sandboxWriter), or a website page's in serveWebsite; the
	// dashboard's is dropped here, before the cluster proxy, so a proxied
	// answer carries only the policy the holding node sets.
	w.Header().Del("Content-Security-Policy")

	// Cluster proxy: forward to the correct node if this isn't the primary
	// Skip if already proxied (X-VaultS3-Proxy header present) to prevent loops
	// A presigned POST names its key inside the form, so routing it here by
	// the bucket alone sent it to the bucket's node, which then stored a key
	// that GET looks for on other nodes: the object was unreadable everywhere.
	// servePolicyPost reads the form first and routes by the real key.
	if h.clusterProxy != nil && r.Header.Get("X-VaultS3-Proxy") == "" && !isPolicyPost(r, bucket, key) {
		if h.clusterProxy(w, r, bucket, h.websiteRouteKey(r, bucket, key)) {
			return
		}
	}

	// Everything this handler serves is a user's content, served from the
	// dashboard's own origin: a type that could run as a page runs no script
	// (see sandboxWriter). A website page is given its scripts back in
	// serveWebsite, in an origin of its own. Set after the cluster proxy: the
	// node holding the object decides, and a policy set here too was sent
	// alongside a proxied website page's own, and browsers enforce both.
	w = &sandboxWriter{ResponseWriter: w}

	// A version ID names a file under its key's version folder; one with a
	// path separator named another key's version (see storage.VersionIDProblem).
	if vs, ok := r.URL.Query()["versionId"]; ok {
		for _, v := range vs {
			if storage.VersionIDProblem(v) != "" {
				writeS3Error(w, "InvalidArgument", "Invalid version id specified", http.StatusBadRequest)
				return
			}
		}
	}

	// Reject path traversal in keys
	if key != "" {
		// S3 limits a key to 1024 bytes, and the disk a path segment to 255:
		// a longer one failed deep in the engine with a 500 and the object's
		// path on disk in the log. Only a new object is refused: with packing
		// on, a small object's key is not a file name, and such an object
		// stored before must stay readable, deletable, and open to every
		// other request (a legal hold must still be liftable).
		if (r.Method == http.MethodPut || r.Method == http.MethodPost) && keyTooLong(key) && !objectStored(h.store, bucket, key) {
			writeS3Error(w, "KeyTooLongError", "Your key is too long", http.StatusBadRequest)
			return
		}
		if msg := objectKeyProblem(key); msg != "" {
			writeS3Error(w, "InvalidArgument", msg, http.StatusBadRequest)
			return
		}
		// A key that is not valid UTF-8 cannot be saved in its record (see
		// storage.NewKeyProblem). As with a long key, only a new object is
		// refused, so one an earlier version stored stays open to requests.
		if (r.Method == http.MethodPut || r.Method == http.MethodPost) && !utf8.ValidString(key) && !objectStored(h.store, bucket, key) {
			writeS3Error(w, "InvalidArgument", storage.NewKeyProblem(key), http.StatusBadRequest)
			return
		}
	}

	// Record request metrics
	if h.metrics != nil {
		h.metrics.RecordRequest(r.Method)
		if r.ContentLength > 0 {
			h.metrics.RecordBytesIn(r.ContentLength)
		}
		if bucket != "" {
			h.metrics.RecordBucketRequest(bucket, r.Method)
			if r.ContentLength > 0 {
				h.metrics.RecordBucketBytesIn(bucket, r.ContentLength)
			}
		}
	}

	// Wrap writer to capture status code for activity log
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	w = sw
	defer func() {
		if h.onActivity != nil && bucket != "" {
			clientIP := r.RemoteAddr
			if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
				clientIP = strings.SplitN(fwd, ",", 2)[0]
			}
			h.onActivity(r.Method, bucket, key, sw.status, r.ContentLength, strings.TrimSpace(clientIP))
		}
	}()

	// Handle CORS preflight
	if r.Method == http.MethodOptions && bucket != "" {
		h.handleCORSPreflight(w, r, bucket)
		return
	}

	// Drain gate: a node being evacuated (POST /api/v1/cluster/drain) rejects new
	// object writes with 503 while still serving reads, so it can be replaced or
	// taken down for maintenance without failing GETs.
	if h.draining() && writesObjects(r, bucket, key) {
		writeS3Error(w, "SlowDown", "This node is draining and not accepting writes", http.StatusServiceUnavailable)
		return
	}

	// Add CORS response headers if configured
	if bucket != "" {
		h.addCORSHeaders(w, r, bucket)
	}

	// Check for public-read policy bypass on GET/HEAD object requests
	authRequired := true
	// publicGrant: the bucket policy grants this read to everyone. A signed
	// request for it is authenticated (so a made-up signature is refused) but
	// then allowed by the grant unless the key's own policy denies it, as on
	// AWS, where a "Principal":"*" grant covers signed callers too.
	publicGrant := false
	if bucket != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		// The key is part of this decision: a policy scoped to one prefix
		// publishes that prefix only, never the rest of the bucket.
		anonCtx := anonymousPolicyContext(r)
		// The policy is asked about the action this request really is: an
		// object's tags, ACL, attributes, legal hold or retention, its upload
		// parts and its older versions (?versionId) are separate actions on
		// AWS. Every GET of a key was asked about s3:GetObject, so a public
		// bucket gave away every object's tags, and every old version to
		// anyone who knew its ID, even after a delete. A policy that grants
		// one of those actions to everyone still makes it public.
		if key != "" && h.store.IsObjectPublicAction(bucket, key, mapMethodToAction(r.Method, bucket, key, r.URL.Query()), anonCtx) {
			publicGrant = true
			// As on AWS, an anonymous read cannot choose its response
			// headers: ?response-content-type=text/html made any public
			// object a page served from the dashboard's own origin. A
			// request with overrides is authenticated like any other, so a
			// made-up Authorization header or X-Amz-Signature does not get
			// them past this (the waiver would have skipped checking it).
			switch {
			case !hasResponseOverride(r.URL.Query()):
				authRequired = false
			case !isSignedRequest(r):
				writeS3Error(w, "InvalidRequest", "Request specific response headers cannot be used for anonymous GET requests.", http.StatusBadRequest)
				return
			}
		}
		// A policy granting s3:ListBucket to everyone makes the object listing
		// itself public. This is only ever the plain listing: every bucket
		// sub-resource (?policy, ?acl, ...) still requires authentication, so a
		// public bucket never leaks its own configuration.
		if key == "" && isPlainBucketListing(r) && h.store.IsBucketPublicList(bucket, anonCtx) {
			authRequired = false
		}
		// A website bucket is public only for what the website handler serves:
		// a GET or HEAD with no query string. Any query is an S3 API call and
		// keeps its authentication. This used to waive it for every GET and HEAD
		// on the bucket, so an anonymous ?list-type=2, ?versions, ?policy,
		// ?notification or ?versionId= on a website bucket was answered in full.
		// Public Access Block and a bucket-policy Deny still apply to it.
		if servesAsWebsite(r) && h.store.IsBucketWebsite(bucket) && h.websiteOpenToAnonymous(bucket, key, anonCtx) {
			authRequired = false
		}
	}

	// The TCP peer is the only client address the caller cannot choose, so it
	// is what rate limiting, the IP allowlist and every IAM condition see.
	// X-Forwarded-For is kept for the audit log alone, where it is useful
	// behind a proxy and harmless if forged.
	rateLimitIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	if rateLimitIP == "" {
		rateLimitIP = r.RemoteAddr
	}
	clientIP := rateLimitIP
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		clientIP = strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0])
	}

	// Rate limit by address before anything else. The per-key bucket is charged
	// only once the key has been proven below: it used to be charged here from
	// the unsigned Authorization header, so anyone could drain a victim key's
	// allowance just by naming it, and the victim's own requests then failed.
	if h.rateLimiter != nil && !h.rateLimiter.Allow(rateLimitIP, "") {
		w.Header().Set("Retry-After", "1")
		writeS3Error(w, "SlowDown", "Rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	// A form upload signed with a POST policy carries its credentials in the
	// form, so it is authenticated and authorized from there, before its file
	// is read (postpolicy.go).
	if isPolicyPost(r, bucket, key) {
		h.servePolicyPost(w, r, bucket, rateLimitIP, clientIP)
		return
	}

	// Authenticate and authorize
	if authRequired {
		identity, err := h.auth.Authenticate(r)
		if err != nil {
			// The reason goes to the log. The client gets a fixed message per
			// error code, so a refusal cannot be used to learn which state a
			// guessed credential is in.
			slog.Info("s3: request refused at authentication", "reason", err.Error(), "remote", rateLimitIP)
			// Log authentication failure for security monitoring
			if h.onAudit != nil {
				action := mapMethodToAction(r.Method, bucket, key, r.URL.Query())
				resource := formatResource(bucket, key)
				accessKey := extractAccessKeyFromAuth(r)
				h.onAudit(accessKey, "", action, resource, "Deny", clientIP, http.StatusForbidden)
			}
			writeAuthError(w, err)
			return
		}

		if h.rateLimiter != nil && !h.allowKey(identity.AccessKey) {
			w.Header().Set("Retry-After", "1")
			writeS3Error(w, "SlowDown", "Rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		// IP access check — use RemoteAddr (tamper-proof), not X-Forwarded-For
		if err := h.auth.CheckIPAccess(identity, rateLimitIP); err != nil {
			// The error names the ranges it compared against, which are the
			// operator's, not the caller's, to know.
			slog.Info("s3: request refused by the IP access list", "reason", err.Error(),
				"remote", rateLimitIP, "access_key", identity.AccessKey)
			if h.onAudit != nil {
				action := mapMethodToAction(r.Method, bucket, key, r.URL.Query())
				resource := formatResource(bucket, key)
				h.onAudit(identity.AccessKey, identity.UserID, action, resource, "Deny", clientIP, http.StatusForbidden)
			}
			writeS3Error(w, "AccessDenied", "Access Denied", http.StatusForbidden)
			return
		}

		// The condition context IAM and the external authorizer evaluate. Its
		// aws:SourceIp used to be the client-supplied X-Forwarded-For, so a
		// policy allowing one address range was satisfied by anyone who sent
		// that header.
		reqCtx := requestConditionContext(r)

		// Authorize non-admin identities. Admin skips authorization altogether,
		// which also means it never reaches the external authorizer, so say that
		// once: a webhook that never fires otherwise looks broken (issue #52).
		if identity.IsAdmin {
			h.auth.ExternalAuth().NoteAdminBypass()
		}
		if !identity.IsAdmin {
			action := mapMethodToAction(r.Method, bucket, key, r.URL.Query())
			resource := formatResource(bucket, key)
			err := h.auth.AuthorizeWithContext(identity, action, resource, reqCtx)
			// Not over an explicit Deny, a policy that failed to load, or a
			// refusal from the external authorizer.
			var external *iam.DeniedError
			if err != nil && publicGrant && !identity.PolicyLoadFailed && !errors.As(err, &external) {
				if _, explicitDeny := iam.EvaluateIdentity(identity, action, resource, reqCtx); !explicitDeny &&
					!h.auth.BucketPolicyDenies(identity, action, resource, reqCtx) {
					err = nil
				}
			}
			if err != nil {
				slog.Info("s3: request refused by policy", "reason", err.Error(), "access_key", identity.AccessKey)
				if h.onAudit != nil {
					h.onAudit(identity.AccessKey, identity.UserID, action, resource, "Deny", clientIP, http.StatusForbidden)
				}
				writeS3Error(w, "AccessDenied", "Access Denied", http.StatusForbidden)
				return
			}
			// A copy reads its SOURCE as well as writing its destination, and the
			// action above only covers the destination. Without this a user with
			// write access to one bucket could copy any object out of any other
			// bucket and then read it from their own, which defeats the read side
			// of the policy model entirely (security assessment finding 13).
			//
			// The source is parsed by the same function the copy handlers use. It
			// used to be parsed three different ways, so the key authorized here
			// was not always the key the handler then read.
			if hdr := r.Header.Get("X-Amz-Copy-Source"); hdr != "" {
				if src, perr := parseCopySourceHeader(hdr); perr == nil {
					srcAction := "s3:GetObject"
					if src.versionID != "" {
						srcAction = "s3:GetObjectVersion"
					}
					srcResource := formatResource(src.bucket, src.key)
					if err := h.auth.AuthorizeWithContext(identity, srcAction, srcResource, reqCtx); err != nil {
						slog.Info("s3: copy refused on its source", "reason", err.Error(), "access_key", identity.AccessKey)
						if h.onAudit != nil {
							h.onAudit(identity.AccessKey, identity.UserID, srcAction, srcResource, "Deny", clientIP, http.StatusForbidden)
						}
						writeS3Error(w, "AccessDenied", "Access Denied", http.StatusForbidden)
						return
					}
				}
				// An unparseable source is refused by the handler before it reads
				// anything, so there is no source to authorize here.
			}
			// Record allowed access
			if h.onAudit != nil {
				h.onAudit(identity.AccessKey, identity.UserID, action, resource, "Allow", clientIP, 0)
			}
			// Carry the identity forward for handlers that authorize per entry.
			r = withIdentity(r, identity, reqCtx)
		} else {
			// Admins skip policy evaluation, but per-entry checks still need the
			// identity to see that.
			r = withIdentity(r, identity, reqCtx)
			if h.onAudit != nil {
				action := mapMethodToAction(r.Method, bucket, key, r.URL.Query())
				resource := formatResource(bucket, key)
				h.onAudit(identity.AccessKey, identity.UserID, action, resource, "Allow", clientIP, 0)
			}
		}
	}

	// A request naming a multipart upload this node does not hold goes to the
	// node that holds it as it arrived, before its body is touched. It used to
	// be forwarded only once the handler looked the upload up, after the body
	// was decoded: the holder then got decoded bytes under a STREAMING-* payload
	// hash, without the Content-Encoding the client had signed, and refused the
	// part.
	if uploadID := r.URL.Query().Get("uploadId"); uploadID != "" && key != "" && h.objects.forwardToUploadHolder(w, r, uploadID) {
		return
	}

	// Low on disk space (storage.SpaceGuard): new data is refused before its
	// body is read, while deletes go on and free it. After the hand-off above,
	// so a part for an upload another node holds is judged by that node.
	if h.objects.space.Low() && addsData(r, key) {
		writeInsufficientStorage(w)
		return
	}

	// Decode an aws-chunked (streaming) request body, if present, before any
	// handler reads it. Must run after auth (which signs the STREAMING-* literal,
	// not the body). Without this, HTTPS/HTTP-2 uploads from modern SDKs are stored
	// with their chunk framing intact and corrupted.
	//
	// The signature covers the body's declared SHA-256, or for a signed
	// streaming upload the first link of a chain of chunk signatures, never
	// the body itself. Both are checked against what arrives, so a body
	// replaced in transit is refused (see payloadsig.go).
	var signer *chunkSigner
	if isSignedStreaming(r) {
		// Only a header-signed request has a signature to chain from, so a
		// presigned or anonymous one claiming signed chunks is refused here.
		s, err := h.auth.chunkSignerFor(r)
		if err != nil {
			slog.Info("s3: signed streaming upload refused", "reason", err.Error(), "remote", rateLimitIP)
			writeS3Error(w, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.", http.StatusForbidden)
			return
		}
		signer = s
	}
	decodeAwsChunked(r, signer)
	if err := verifyPayloadHash(r, streamsToEngine(r, key)); err != nil {
		if !writeReqError(w, err) {
			writeS3Error(w, "IncompleteBody", "The request body could not be read.", http.StatusBadRequest)
		}
		return
	}

	// Replication loop prevention: use a per-request ObjectHandler copy with
	// notification/replication/lambda callbacks disabled for replication peers.
	// This avoids mutating shared state from concurrent goroutines.
	if r.Header.Get("X-VaultS3-Replication") != "" && authRequired {
		identity, _ := h.auth.Authenticate(r)
		if identity != nil && h.isReplicationPeer(identity.AccessKey) {
			replicaObjects := *h.objects
			replicaObjects.onNotification = nil
			replicaObjects.onReplication = nil
			replicaObjects.onLambda = nil
			h = &Handler{
				store:               h.store,
				engine:              h.engine,
				auth:                h.auth,
				buckets:             h.buckets,
				objects:             &replicaObjects,
				encryptionEnabled:   h.encryptionEnabled,
				domain:              h.domain,
				metrics:             h.metrics,
				onActivity:          h.onActivity,
				onAudit:             h.onAudit,
				onNotification:      h.onNotification,
				onReplication:       h.onReplication,
				onScan:              h.onScan,
				onSearchUpdate:      h.onSearchUpdate,
				onLambda:            h.onLambda,
				rateLimiter:         h.rateLimiter,
				accessUpdater:       h.accessUpdater,
				replicationPeerKeys: h.replicationPeerKeys,
			}
		}
	}

	// Static website serving — intercept before normal routing
	if bucket != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if servesAsWebsite(r) && h.store.IsBucketWebsite(bucket) {
			h.serveWebsite(w, r, bucket, key)
			return
		}
	}

	// Route based on path and method
	switch {
	case bucket == "":
		// Service-level operations (e.g., ListBuckets)
		if r.Method == http.MethodGet {
			h.buckets.ListBuckets(w, r)
			return
		}

	case key == "":
		// Bucket-level operations
		bq := r.URL.Query()

		// Policy operations
		if _, ok := bq["policy"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketPolicy(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketPolicy(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketPolicy(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Notification configuration
		if _, ok := bq["notification"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketNotification(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketNotification(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketNotification(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Lambda trigger configuration
		if _, ok := bq["lambda"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketLambda(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketLambda(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketLambda(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// CORS operations
		if _, ok := bq["cors"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketCORS(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketCORS(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketCORS(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Website operations
		if _, ok := bq["website"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketWebsite(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketWebsite(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketWebsite(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Lifecycle operations
		if _, ok := bq["lifecycle"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketLifecycle(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketLifecycle(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketLifecycle(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Versioning operations
		if _, ok := bq["versioning"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketVersioning(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketVersioning(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// List object versions
		if _, ok := bq["versions"]; ok {
			if r.Method == http.MethodGet {
				h.objects.ListObjectVersions(w, r, bucket)
			} else {
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Object Lock (default retention) operations
		if _, ok := bq["object-lock"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.objects.PutBucketObjectLockConfig(w, r, bucket)
			case http.MethodGet:
				h.objects.GetBucketObjectLockConfig(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Bucket location
		if _, ok := bq["location"]; ok {
			if r.Method == http.MethodGet {
				h.buckets.GetBucketLocation(w, r, bucket)
			} else {
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Bucket tagging
		if _, ok := bq["tagging"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketTagging(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketTagging(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketTagging(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Bucket ACL
		if _, ok := bq["acl"]; ok {
			switch r.Method {
			case http.MethodGet:
				h.buckets.GetBucketACL(w, r, bucket)
			case http.MethodPut:
				h.buckets.PutBucketACL(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Bucket encryption
		if _, ok := bq["encryption"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketEncryption(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketEncryption(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketEncryption(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Public access block
		if _, ok := bq["publicAccessBlock"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutPublicAccessBlock(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetPublicAccessBlock(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeletePublicAccessBlock(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Replication configuration
		if _, ok := bq["replication"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketReplication(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketReplication(w, r, bucket)
			case http.MethodDelete:
				h.buckets.DeleteBucketReplication(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Bucket logging
		if _, ok := bq["logging"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketLogging(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketLogging(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// List multipart uploads
		if _, ok := bq["uploads"]; ok {
			if r.Method == http.MethodGet {
				h.objects.ListMultipartUploads(w, r, bucket)
			} else {
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Per-bucket durability: erasure coding and replica count (issue #39)
		if _, ok := bq["durability"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketDurability(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketDurability(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Quota operations
		if _, ok := bq["quota"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.buckets.PutBucketQuota(w, r, bucket)
			case http.MethodGet:
				h.buckets.GetBucketQuota(w, r, bucket)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		switch r.Method {
		case http.MethodPut:
			h.buckets.CreateBucket(w, r, bucket)
		case http.MethodDelete:
			h.buckets.DeleteBucket(w, r, bucket)
		case http.MethodHead:
			h.buckets.HeadBucket(w, r, bucket)
		case http.MethodGet:
			if r.URL.Query().Get("list-type") == "2" {
				h.objects.ListObjects(w, r, bucket)
			} else {
				h.objects.ListObjectsV1(w, r, bucket)
			}
		case http.MethodPost:
			if _, ok := bq["delete"]; ok {
				h.objects.BatchDelete(w, r, bucket)
			} else if r.Header.Get("Content-Type") != "" && strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data") {
				h.objects.PostUpload(w, r, bucket)
			} else {
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
		default:
			writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
		}

	default:
		// Object-level operations
		q := r.URL.Query()

		// Legal hold operations
		if _, ok := q["legal-hold"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.objects.PutObjectLegalHold(w, r, bucket, key)
			case http.MethodGet:
				h.objects.GetObjectLegalHold(w, r, bucket, key)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Retention operations
		if _, ok := q["retention"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.objects.PutObjectRetention(w, r, bucket, key)
			case http.MethodGet:
				h.objects.GetObjectRetention(w, r, bucket, key)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Object attributes
		if _, ok := q["attributes"]; ok {
			if r.Method == http.MethodGet {
				h.objects.GetObjectAttributes(w, r, bucket, key)
			} else {
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Object ACL
		if _, ok := q["acl"]; ok {
			switch r.Method {
			case http.MethodGet:
				h.objects.GetObjectACL(w, r, bucket, key)
			case http.MethodPut:
				h.objects.PutObjectACL(w, r, bucket, key)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Check for tagging operations
		if _, ok := q["tagging"]; ok {
			switch r.Method {
			case http.MethodPut:
				h.objects.PutObjectTagging(w, r, bucket, key)
			case http.MethodGet:
				h.objects.GetObjectTagging(w, r, bucket, key)
			case http.MethodDelete:
				h.objects.DeleteObjectTagging(w, r, bucket, key)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// RestoreObject
		if _, ok := q["restore"]; ok {
			if r.Method == http.MethodPost {
				h.objects.RestoreObject(w, r, bucket, key)
				return
			}
		}

		// S3 Select
		if _, ok := q["select"]; ok {
			if r.Method == http.MethodPost {
				h.objects.SelectObjectContent(w, r, bucket, key)
				return
			}
		}

		// Check for multipart upload operations
		if _, ok := q["uploads"]; ok {
			// POST /{bucket}/{key}?uploads = CreateMultipartUpload
			if r.Method == http.MethodPost {
				h.objects.CreateMultipartUpload(w, r, bucket, key)
				return
			}
		}
		if uploadID := q.Get("uploadId"); uploadID != "" {
			// Validate uploadID is hex-only to prevent path traversal
			if !isValidUploadID(uploadID) {
				writeS3Error(w, "InvalidArgument", "Invalid uploadId", http.StatusBadRequest)
				return
			}
			switch r.Method {
			case http.MethodGet:
				h.objects.ListParts(w, r, bucket, key, uploadID)
			case http.MethodPut:
				if r.Header.Get("X-Amz-Copy-Source") != "" {
					h.objects.UploadPartCopy(w, r, bucket, key, uploadID)
				} else {
					h.objects.UploadPart(w, r, bucket, key, uploadID)
				}
			case http.MethodPost:
				// POST /{bucket}/{key}?uploadId=X = CompleteMultipartUpload
				h.objects.CompleteMultipartUpload(w, r, bucket, key, uploadID)
			case http.MethodDelete:
				// DELETE /{bucket}/{key}?uploadId=X = AbortMultipartUpload
				h.objects.AbortMultipartUpload(w, r, bucket, key, uploadID)
			default:
				writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// Validate presigned upload restrictions before processing PUT
		if r.Method == http.MethodPut {
			if err := ValidatePresignedRestrictions(r, bucket, key); err != nil {
				writeS3Error(w, "AccessDenied", err.Error(), http.StatusForbidden)
				return
			}
		}

		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				h.objects.CopyObject(w, r, bucket, key)
			} else {
				h.objects.PutObject(w, r, bucket, key)
			}
		case http.MethodGet:
			h.objects.GetObject(w, r, bucket, key)
		case http.MethodDelete:
			h.objects.DeleteObject(w, r, bucket, key)
		case http.MethodHead:
			h.objects.HeadObject(w, r, bucket, key)
		default:
			writeS3Error(w, "MethodNotAllowed", "Method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// parseRequest extracts bucket and key from the request.
// Supports both virtual-hosted style (bucket.domain/key) and path-style (domain/bucket/key).
func (h *Handler) parseRequest(host, path string) (bucket, key string) {
	// Strip port from host
	if idx := strings.LastIndex(host, ":"); idx != -1 {
		host = host[:idx]
	}

	// Try virtual-hosted style if domain is configured
	if h.domain != "" && strings.HasSuffix(host, "."+h.domain) {
		bucket = strings.TrimSuffix(host, "."+h.domain)
		key = path
		return
	}

	// Fall back to path-style
	return parsePath(path)
}

// bucketSubresources are the query parameters that turn a bucket-level request
// into a configuration operation rather than an object listing. They are listed
// explicitly so anonymous access can be allowed for the listing alone: a new
// sub-resource added to the router without being added here stays authenticated,
// which is the safe direction to fail.
var bucketSubresources = []string{
	"acl", "cors", "delete", "durability", "encryption", "lambda", "lifecycle",
	"location", "logging", "notification", "object-lock", "policy",
	"publicAccessBlock", "quota", "replication", "tagging", "uploads",
	"versioning", "versions", "website",
}

// isPlainBucketListing reports whether a bucket-level GET is an ordinary object
// listing (ListObjects v1/v2) and not a sub-resource read.
func isPlainBucketListing(r *http.Request) bool {
	q := r.URL.Query()
	for _, sub := range bucketSubresources {
		if _, ok := q[sub]; ok {
			return false
		}
	}
	return true
}

func parsePath(path string) (bucket, key string) {
	if path == "" {
		return "", ""
	}
	parts := strings.SplitN(path, "/", 2)
	bucket = parts[0]
	if len(parts) > 1 {
		key = parts[1]
	}
	return
}

// subresourceAction is the IAM action for one (sub-resource, method) pair. It
// is keyed on the method because each verb on a sub-resource is a different
// permission: s3:PutLifecycleConfiguration is not s3:CreateBucket, and
// s3:DeleteBucketPolicy is not s3:GetBucketPolicy.
type subresourceAction struct {
	sub     string
	actions map[string]string
}

// bucketActions lists the bucket sub-resources in the order the router tests
// them, so a request naming two of them is mapped to the one that is actually
// served. Every sub-resource used to fall back on the bare method: any PUT was
// s3:CreateBucket, any GET s3:ListBucket and any DELETE s3:DeleteBucket, so a
// user allowed only to create buckets could rewrite a bucket's lifecycle,
// website, replication and notification configuration, and DELETE ?policy was
// authorized as s3:GetBucketPolicy. The names are the AWS ones, including where
// AWS deletes a configuration under its Put action.
var bucketActions = []subresourceAction{
	{"policy", map[string]string{http.MethodPut: "s3:PutBucketPolicy", http.MethodGet: "s3:GetBucketPolicy", http.MethodDelete: "s3:DeleteBucketPolicy"}},
	{"notification", map[string]string{http.MethodPut: "s3:PutBucketNotification", http.MethodGet: "s3:GetBucketNotification", http.MethodDelete: "s3:PutBucketNotification"}},
	{"lambda", map[string]string{http.MethodPut: "s3:PutBucketNotification", http.MethodGet: "s3:GetBucketNotification", http.MethodDelete: "s3:PutBucketNotification"}},
	{"cors", map[string]string{http.MethodPut: "s3:PutBucketCORS", http.MethodGet: "s3:GetBucketCORS", http.MethodDelete: "s3:PutBucketCORS"}},
	{"website", map[string]string{http.MethodPut: "s3:PutBucketWebsite", http.MethodGet: "s3:GetBucketWebsite", http.MethodDelete: "s3:DeleteBucketWebsite"}},
	{"lifecycle", map[string]string{http.MethodPut: "s3:PutLifecycleConfiguration", http.MethodGet: "s3:GetLifecycleConfiguration", http.MethodDelete: "s3:PutLifecycleConfiguration"}},
	{"versioning", map[string]string{http.MethodPut: "s3:PutBucketVersioning", http.MethodGet: "s3:GetBucketVersioning"}},
	{"versions", map[string]string{http.MethodGet: "s3:ListBucketVersions"}},
	{"object-lock", map[string]string{http.MethodPut: "s3:PutBucketObjectLockConfiguration", http.MethodGet: "s3:GetBucketObjectLockConfiguration"}},
	{"location", map[string]string{http.MethodGet: "s3:GetBucketLocation"}},
	{"tagging", map[string]string{http.MethodPut: "s3:PutBucketTagging", http.MethodGet: "s3:GetBucketTagging", http.MethodDelete: "s3:PutBucketTagging"}},
	{"acl", map[string]string{http.MethodPut: "s3:PutBucketAcl", http.MethodGet: "s3:GetBucketAcl"}},
	{"encryption", map[string]string{http.MethodPut: "s3:PutEncryptionConfiguration", http.MethodGet: "s3:GetEncryptionConfiguration", http.MethodDelete: "s3:PutEncryptionConfiguration"}},
	{"publicAccessBlock", map[string]string{http.MethodPut: "s3:PutBucketPublicAccessBlock", http.MethodGet: "s3:GetBucketPublicAccessBlock", http.MethodDelete: "s3:PutBucketPublicAccessBlock"}},
	{"replication", map[string]string{http.MethodPut: "s3:PutReplicationConfiguration", http.MethodGet: "s3:GetReplicationConfiguration", http.MethodDelete: "s3:PutReplicationConfiguration"}},
	{"logging", map[string]string{http.MethodPut: "s3:PutBucketLogging", http.MethodGet: "s3:GetBucketLogging"}},
	{"uploads", map[string]string{http.MethodGet: "s3:ListBucketMultipartUploads"}},
	// VaultS3's own sub-resources have no AWS action. They get names of their
	// own, so only a policy granting them by name or by wildcard reaches them.
	{"durability", map[string]string{http.MethodPut: "s3:PutBucketDurability", http.MethodGet: "s3:GetBucketDurability"}},
	{"quota", map[string]string{http.MethodPut: "s3:PutBucketQuota", http.MethodGet: "s3:GetBucketQuota"}},
}

// objectActions is the same for object sub-resources, in router order. The
// second map is the action when the request names a ?versionId, which AWS
// treats as a separate permission.
var objectActions = []struct {
	sub       string
	actions   map[string]string
	versioned map[string]string
}{
	{"legal-hold", map[string]string{http.MethodPut: "s3:PutObjectLegalHold", http.MethodGet: "s3:GetObjectLegalHold"}, nil},
	{"retention", map[string]string{http.MethodPut: "s3:PutObjectRetention", http.MethodGet: "s3:GetObjectRetention"}, nil},
	{"attributes", map[string]string{http.MethodGet: "s3:GetObjectAttributes"}, map[string]string{http.MethodGet: "s3:GetObjectVersionAttributes"}},
	{"acl", map[string]string{http.MethodPut: "s3:PutObjectAcl", http.MethodGet: "s3:GetObjectAcl"},
		map[string]string{http.MethodPut: "s3:PutObjectVersionAcl", http.MethodGet: "s3:GetObjectVersionAcl"}},
	{"tagging", map[string]string{http.MethodPut: "s3:PutObjectTagging", http.MethodGet: "s3:GetObjectTagging", http.MethodDelete: "s3:DeleteObjectTagging"},
		map[string]string{http.MethodPut: "s3:PutObjectVersionTagging", http.MethodGet: "s3:GetObjectVersionTagging", http.MethodDelete: "s3:DeleteObjectVersionTagging"}},
}

// mapMethodToAction maps an HTTP method + context to an S3 IAM action.
//
// It has to agree with the router about which operation a request is, because
// the action it returns is the only thing authorized. Anything it cannot place
// is "s3:*", which only a full grant satisfies, so an unknown shape fails closed.
func mapMethodToAction(method, bucket, key string, query map[string][]string) string {
	has := func(name string) bool { _, ok := query[name]; return ok }

	if key != "" {
		// A ?versionId names one specific version, which S3 treats as a separate
		// action from operating on the current version. s3:DeleteObject creates a
		// delete marker and is recoverable; s3:DeleteObjectVersion destroys a
		// version permanently. Collapsing the two means the standard "let them
		// delete, but never permanently" policy (allow s3:DeleteObject, deny
		// s3:DeleteObjectVersion) protects nothing, because the allow alone would
		// authorize the destructive call.
		versioned := len(query["versionId"]) > 0
		for _, oa := range objectActions {
			if !has(oa.sub) {
				continue
			}
			if versioned && oa.versioned != nil {
				if a, ok := oa.versioned[method]; ok {
					return a
				}
			}
			if a, ok := oa.actions[method]; ok {
				return a
			}
			return "s3:*"
		}
		// These three are POST-only in the router. Any other method falls
		// through to the plain object operation, and so does the mapping. A POST
		// on a key used to reach s3:* every time, so a user allowed s3:PutObject
		// could not upload in parts at all.
		if method == http.MethodPost {
			switch {
			case has("restore"):
				return "s3:RestoreObject"
			case has("select"):
				return "s3:GetObject"
			case has("uploads"):
				return "s3:PutObject"
			}
		}
		if len(query["uploadId"]) > 0 && query["uploadId"][0] != "" {
			switch method {
			case http.MethodGet:
				return "s3:ListMultipartUploadParts"
			case http.MethodPut, http.MethodPost:
				return "s3:PutObject"
			case http.MethodDelete:
				return "s3:AbortMultipartUpload"
			}
			return "s3:*"
		}
		switch method {
		case http.MethodGet, http.MethodHead:
			if versioned {
				return "s3:GetObjectVersion"
			}
			return "s3:GetObject"
		case http.MethodPut:
			return "s3:PutObject"
		case http.MethodDelete:
			if versioned {
				return "s3:DeleteObjectVersion"
			}
			return "s3:DeleteObject"
		}
		return "s3:*"
	}

	if bucket != "" {
		for _, ba := range bucketActions {
			if !has(ba.sub) {
				continue
			}
			if a, ok := ba.actions[method]; ok {
				return a
			}
			return "s3:*"
		}
		switch method {
		case http.MethodPost:
			// DeleteObjects names its objects in the body, so the route can only
			// authorize the weakest thing it implies. It used to fall through to
			// s3:*, which failed closed but meant a user holding s3:DeleteObject
			// could not batch delete at all. BatchDelete now authorizes every entry
			// individually, including s3:DeleteObjectVersion for entries naming a
			// version, so requiring s3:DeleteObject here is the floor, not the whole
			// check.
			if has("delete") {
				return "s3:DeleteObject"
			}
			// A browser form upload names its key in the body too. PostUpload
			// authorizes s3:PutObject on that key once it has read it.
			return "s3:PutObject"
		case http.MethodPut:
			return "s3:CreateBucket"
		case http.MethodDelete:
			return "s3:DeleteBucket"
		case http.MethodGet, http.MethodHead:
			return "s3:ListBucket"
		}
		return "s3:*"
	}

	if method == http.MethodGet {
		return "s3:ListAllMyBuckets"
	}
	return "s3:*"
}

// formatResource creates an S3 ARN from bucket and key.
func formatResource(bucket, key string) string {
	if bucket == "" {
		return "*"
	}
	if key == "" {
		return "arn:aws:s3:::" + bucket
	}
	return "arn:aws:s3:::" + bucket + "/" + key
}

// handleCORSPreflight handles OPTIONS requests for CORS preflight.
func (h *Handler) handleCORSPreflight(w http.ResponseWriter, r *http.Request, bucket string) {
	// Refusals vary too: a cached refusal for one origin or method must not
	// hide a later request that a rule allows.
	addVary(w.Header(), "Origin", "Access-Control-Request-Method", "Access-Control-Request-Headers")
	// nil means the bucket has no CORS configuration, which is a refusal here
	// rather than an error, and must not be ranged over.
	cfg, err := h.store.GetCORSConfig(bucket)
	if err != nil || cfg == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	origin := r.Header.Get("Origin")
	requestMethod := r.Header.Get("Access-Control-Request-Method")

	for _, rule := range cfg.Rules {
		if !matchOrigin(rule.AllowedOrigins, origin) {
			continue
		}
		if !matchMethod(rule.AllowedMethods, requestMethod) {
			continue
		}

		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", strings.Join(rule.AllowedMethods, ", "))
		if len(rule.AllowedHeaders) > 0 {
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(rule.AllowedHeaders, ", "))
		}
		if rule.MaxAgeSecs > 0 {
			w.Header().Set("Access-Control-Max-Age", fmt.Sprintf("%d", rule.MaxAgeSecs))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	w.WriteHeader(http.StatusForbidden)
}

// addCORSHeaders adds CORS response headers if a matching rule exists.
func (h *Handler) addCORSHeaders(w http.ResponseWriter, r *http.Request, bucket string) {
	// Even a request without Origin can populate a shared cache. It must not
	// replace the response whose CORS headers a browser needs.
	addVary(w.Header(), "Origin")
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}

	// A bucket with no CORS configuration yields (nil, nil), not an error, so
	// the nil has to be checked separately or this ranges over a nil pointer.
	// This runs before authentication, so anonymous traffic reaches it.
	cfg, err := h.store.GetCORSConfig(bucket)
	if err != nil || cfg == nil {
		return
	}

	for _, rule := range cfg.Rules {
		if matchOrigin(rule.AllowedOrigins, origin) && matchMethod(rule.AllowedMethods, r.Method) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			if len(rule.ExposeHeaders) > 0 {
				w.Header().Set("Access-Control-Expose-Headers", strings.Join(rule.ExposeHeaders, ", "))
			}
			return
		}
	}
}

// addVary preserves values set by other middleware, including Vary: *, without
// duplicating a field that is already listed with different casing.
func addVary(header http.Header, fields ...string) {
	seen := make(map[string]bool)
	for _, value := range header.Values("Vary") {
		for _, field := range strings.Split(value, ",") {
			field = strings.ToLower(strings.TrimSpace(field))
			if field == "*" {
				return
			}
			seen[field] = true
		}
	}
	for _, field := range fields {
		if !seen[strings.ToLower(field)] {
			header.Add("Vary", field)
			seen[strings.ToLower(field)] = true
		}
	}
}

func matchOrigin(allowed []string, origin string) bool {
	for _, a := range allowed {
		if a == "*" || a == origin {
			return true
		}
	}
	return false
}

func matchMethod(allowed []string, method string) bool {
	for _, a := range allowed {
		if strings.EqualFold(a, method) {
			return true
		}
	}
	return false
}

// isValidUploadID checks that an upload ID contains only hex characters.
func isValidUploadID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// extractAccessKeyFromAuth quickly extracts the access key from an Authorization header
// without performing full signature validation. Returns empty string if not found.
func extractAccessKeyFromAuth(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	// AWS4-HMAC-SHA256 Credential=ACCESS_KEY/date/region/s3/aws4_request, ...
	if idx := strings.Index(auth, "Credential="); idx != -1 {
		rest := auth[idx+len("Credential="):]
		if slash := strings.Index(rest, "/"); slash != -1 {
			return rest[:slash]
		}
	}
	// Check query string auth (presigned URLs)
	if key := r.URL.Query().Get("X-Amz-Credential"); key != "" {
		if slash := strings.Index(key, "/"); slash != -1 {
			return key[:slash]
		}
	}
	return ""
}

// keyRateLimiter is a limiter that can charge an access key's allowance on its
// own, without charging an address a second time.
type keyRateLimiter interface {
	AllowKey(accessKey string) bool
}

// allowKey charges the per-key allowance of an authenticated request. The
// limiter's two-bucket Allow charges an address as well, so a key is charged
// through a bucket named after it rather than the caller's address, which has
// already been charged once.
func (h *Handler) allowKey(accessKey string) bool {
	if accessKey == "" {
		return true
	}
	if kl, ok := any(h.rateLimiter).(keyRateLimiter); ok {
		return kl.AllowKey(accessKey)
	}
	return h.rateLimiter.Allow("access-key:"+accessKey, accessKey)
}

// requestConditionContext is the context an authenticated request's IAM
// conditions evaluate against. It is the anonymous context, built from the TCP
// peer rather than any header, so the two paths cannot disagree about who is
// asking.
func requestConditionContext(r *http.Request) map[string]string {
	return anonymousPolicyContext(r)
}

// RequestConditionContext is the context IAM conditions are evaluated
// against for r (aws:SourceIp, aws:SecureTransport, aws:UserAgent and so on),
// for a handler outside this package that authorizes with the same rules.
func RequestConditionContext(r *http.Request) map[string]string {
	return requestConditionContext(r)
}

// websiteRouteKey is the key a request is routed by on a cluster. A website
// request for a directory names no object itself, it names the index document
// under it, and that is the object whose holder can answer. Routed by the bare
// path, the request for the site root looked like a bucket listing and went to
// the leader, which answered 404 whenever the page lived on another node.
func (h *Handler) websiteRouteKey(r *http.Request, bucket, key string) string {
	if bucket == "" || (key != "" && !strings.HasSuffix(key, "/")) || !servesAsWebsite(r) {
		return key
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return key
	}
	cfg, err := h.store.GetWebsiteConfig(bucket)
	if err != nil || cfg == nil || cfg.IndexDocument == "" {
		return key
	}
	return key + cfg.IndexDocument
}

// servesAsWebsite reports whether a request on a website bucket is a website
// request rather than an S3 API call. It decides both who may make the request
// anonymously and who serves it, so the two can never disagree. A request with
// any query string, even an empty value such as ?policy, is an API call.
func servesAsWebsite(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.RawQuery == ""
}

// objectKeyProblem says why a key cannot be stored, or "" when it can. Keys are
// stored as paths, so a ".." segment or a leading "/" would reach outside the
// bucket, and a NUL would cut the path short. The router checked only the key in
// the request path, so a Snowball archive entry or a POST upload form field
// named "../victim/a.txt" overwrote another bucket's object. Every way a key
// enters must ask this.
func objectKeyProblem(key string) string {
	return storage.KeyProblem(key)
}

// newObjectKeyProblem is objectKeyProblem for a key carried in a body (a form
// upload, a Snowball entry) that is about to name a new object.
func newObjectKeyProblem(key string) string {
	return storage.NewKeyProblem(key)
}

// anonymousPolicyContext is the condition context a bucket policy is evaluated
// against for an unsigned request. aws:SourceIp is the TCP peer, never the
// client-supplied X-Forwarded-For, which anyone can set to whatever address a
// policy allows. s3:prefix is present only when the request names a prefix, so
// a policy that grants listing under a prefix does not grant a listing with none.
func anonymousPolicyContext(r *http.Request) map[string]string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	ctx := map[string]string{
		"aws:SourceIp":        ip,
		"aws:SecureTransport": strconv.FormatBool(middleware.SecureTransport(r)),
		"aws:CurrentTime":     time.Now().UTC().Format(time.RFC3339),
	}
	if ua := r.UserAgent(); ua != "" {
		ctx["aws:UserAgent"] = ua
	}
	if ref := r.Referer(); ref != "" {
		ctx["aws:Referer"] = ref
	}
	q := r.URL.Query()
	if _, ok := q["prefix"]; ok {
		ctx["s3:prefix"] = q.Get("prefix")
	}
	return ctx
}

// longSegment reports a path segment of key longer than a file name may be.
// keyTooLong reports a key longer than S3 allows, or with a segment longer
// than a file name.
func keyTooLong(key string) bool {
	return len(key) > 1024 || longSegment(key)
}

// objectStored reports whether bucket holds an object (or a version) under key.
func objectStored(store metadata.StoreAPI, bucket, key string) bool {
	m, err := store.GetObjectMeta(bucket, key)
	return err == nil && m != nil
}

func longSegment(key string) bool {
	for _, seg := range strings.Split(key, "/") {
		if len(seg) > 255 {
			return true
		}
	}
	return false
}

// addsData reports a request that stores object data: an upload, a copy or
// a multipart part (a PUT on a key with no subresource, or with partNumber),
// starting or completing a multipart upload, or a restore from the cold
// tier. Requests that change settings are let through, small as they are:
// releasing a legal hold or retention, or a lifecycle rule that expires
// objects, is how a full disk is emptied.
func addsData(r *http.Request, key string) bool {
	q := r.URL.Query()
	switch r.Method {
	case http.MethodPut:
		if key == "" {
			return false
		}
		_, part := q["partNumber"]
		return len(q) == 0 || part
	case http.MethodPost:
		_, uploads := q["uploads"]
		_, complete := q["uploadId"]
		_, restore := q["restore"]
		return key != "" && (uploads || complete || restore)
	}
	return false
}

// SetSpaceGuard wires the free disk space watch (nil: never low).
func (h *Handler) SetSpaceGuard(g *storage.SpaceGuard) { h.objects.space = g }

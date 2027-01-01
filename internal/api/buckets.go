package api

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

type bucketListItem struct {
	Name         string    `json:"name"`
	CreatedAt    time.Time `json:"createdAt"`
	Size         int64     `json:"size"`
	ObjectCount  int64     `json:"objectCount"`
	MaxSizeBytes int64     `json:"maxSizeBytes,omitempty"`
	MaxObjects   int64     `json:"maxObjects,omitempty"`
}

type bucketDetail struct {
	Name         string          `json:"name"`
	CreatedAt    time.Time       `json:"createdAt"`
	Size         int64           `json:"size"`
	ObjectCount  int64           `json:"objectCount"`
	MaxSizeBytes int64           `json:"maxSizeBytes,omitempty"`
	MaxObjects   int64           `json:"maxObjects,omitempty"`
	Policy       json.RawMessage `json:"policy,omitempty"`
	// How much protection this bucket's data gets, after its own overrides are
	// applied to the server defaults (issue #39).
	Durability metadata.Durability `json:"durability"`
}

type createBucketRequest struct {
	Name string `json:"name"`
}

type quotaRequest struct {
	MaxSizeBytes int64 `json:"maxSizeBytes"`
	MaxObjects   int64 `json:"maxObjects"`
}

func (h *APIHandler) handleListBuckets(w http.ResponseWriter, r *http.Request) {
	buckets, err := h.store.ListBuckets()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list buckets")
		return
	}

	// Show only the buckets the caller may list. Returning every name told a
	// low-privileged user exactly what existed and what to aim at, and the
	// console then let them open it (security assessment finding 14).
	names := make([]string, 0, len(buckets))
	for _, b := range buckets {
		names = append(names, b.Name)
	}
	allowed := make(map[string]bool)
	for _, n := range h.visibleBuckets(r, names) {
		allowed[n] = true
	}

	items := make([]bucketListItem, 0, len(buckets))
	for _, b := range buckets {
		if !allowed[b.Name] {
			continue
		}
		size, count := h.bucketStatCounter(b.Name)
		items = append(items, bucketListItem{
			Name:         b.Name,
			CreatedAt:    b.CreatedAt,
			Size:         size,
			ObjectCount:  count,
			MaxSizeBytes: b.MaxSizeBytes,
			MaxObjects:   b.MaxObjects,
		})
	}

	writeJSON(w, http.StatusOK, items)
}

func (h *APIHandler) handleCreateBucket(w http.ResponseWriter, r *http.Request, user string) {
	var req createBucketRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "bucket name is required")
		return
	}
	if err := validateBucketName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Creating a bucket is an IAM action like any other. This route names no
	// existing bucket, so the per-bucket gate never saw it, and any session,
	// including one with no policies at all, could create as many buckets as it
	// liked. Checked before the existence test, so a refused caller cannot use
	// the 409 to probe which names are taken.
	if err := h.authorizeConsoleAction(r, user, consoleAction{action: "s3:CreateBucket", bucket: req.Name}); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}

	if h.store.BucketExists(req.Name) {
		writeError(w, http.StatusConflict, "bucket already exists")
		return
	}

	if err := h.store.CreateBucket(req.Name); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create bucket")
		return
	}
	if err := h.engine.CreateBucketDir(req.Name); err != nil {
		// Roll the record back like the S3 path does. It used to stay, so the
		// bucket listed and answered 409 to a retry while it had no storage
		// directory behind it.
		if derr := h.store.DeleteBucket(req.Name); derr != nil {
			slog.Error("could not roll back a bucket whose storage failed to create",
				"bucket", req.Name, "error", derr)
		}
		writeError(w, http.StatusInternalServerError, "failed to create bucket storage")
		return
	}

	b, _ := h.store.GetBucket(req.Name)
	if b == nil {
		writeJSON(w, http.StatusCreated, bucketListItem{
			Name: req.Name,
		})
		return
	}
	writeJSON(w, http.StatusCreated, bucketListItem{
		Name:      b.Name,
		CreatedAt: b.CreatedAt,
	})
}

func (h *APIHandler) handleGetBucket(w http.ResponseWriter, r *http.Request, name string) {
	b, err := h.store.GetBucket(name)
	if err != nil || b == nil {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	size, count := h.bucketStatCounter(name)
	policyBytes, _ := h.store.GetBucketPolicy(name)

	detail := bucketDetail{
		Name:         b.Name,
		CreatedAt:    b.CreatedAt,
		Size:         size,
		ObjectCount:  count,
		MaxSizeBytes: b.MaxSizeBytes,
		MaxObjects:   b.MaxObjects,
		Durability:   h.store.BucketDurability(name, h.cfg.Erasure.Enabled, h.cfg.Cluster.Placement.ReplicaCount),
	}
	// The route is gated on s3:ListBucket, but the policy names principals,
	// address ranges and prefixes that S3 shows only with s3:GetBucketPolicy.
	// It is left out for a caller without that grant instead of failing the
	// whole page.
	if len(policyBytes) > 0 && h.mayReadBucketPolicy(r, name) {
		detail.Policy = json.RawMessage(policyBytes)
	}

	writeJSON(w, http.StatusOK, detail)
}

// bucketDeletePatience is how long a bucket delete waits for writes committing
// in the bucket to end. A variable for tests.
var bucketDeletePatience = 10 * time.Second

func (h *APIHandler) handleDeleteBucket(w http.ResponseWriter, _ *http.Request, name string) {
	if !h.store.BucketExists(name) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	// As the S3 DeleteBucket: no write commits in the bucket on this node while
	// it is checked and deleted (storage.LockBucketDelete).
	unlockGate, ok := storage.LockBucketDelete(name, bucketDeletePatience)
	if !ok {
		writeError(w, http.StatusConflict, "objects are being written to the bucket, retry")
		return
	}
	defer unlockGate()

	// Emptiness comes from the metadata store, which sees versions and delete
	// markers. The disk walk skipped .vs/ before 5.0.11, so a versioning
	// enabled bucket counted as empty and was deleted with every version in
	// it, locked ones included. An error refuses the delete: an unreadable store is not an
	// empty bucket. The disk count stays as a second check, and its error used
	// to be ignored.
	hasData, err := metadata.BucketHasData(h.store, name)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "could not confirm the bucket is empty, retry")
		return
	}
	if hasData {
		writeError(w, http.StatusConflict, "bucket is not empty: delete every object version and delete marker first")
		return
	}
	_, count, err := h.engine.BucketSize(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusServiceUnavailable, "could not confirm the bucket is empty, retry")
		return
	}
	if count > 0 {
		writeError(w, http.StatusConflict, "bucket is not empty")
		return
	}

	// Two phases, object metadata first. When metadata is sharded the records
	// live in the shard that owns the bucket, not with the bucket record, so
	// dropping the bucket while that shard is unreachable would strand them:
	// nothing would own them and a bucket recreated with the same name would
	// inherit them (issue #50).
	if err := h.store.DeleteBucketObjectMeta(name); err != nil {
		if metadata.IsBucketNotEmpty(err) {
			writeError(w, http.StatusConflict, "bucket is not empty")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "could not clear the bucket's object metadata, retry")
		return
	}
	if err := h.store.DeleteBucket(name); err != nil {
		if metadata.IsBucketNotEmpty(err) {
			writeError(w, http.StatusConflict, "bucket is not empty")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete bucket")
		return
	}
	// The policy and the folder go only once the bucket is gone. Removed
	// before the metadata steps, a delete those refused (a write committed
	// through another node) left the bucket without its policy, Denies
	// included.
	h.store.DeleteBucketPolicy(name)
	h.engine.DeleteBucketDir(name)

	w.WriteHeader(http.StatusNoContent)
}

func (h *APIHandler) handlePutBucketPolicy(w http.ResponseWriter, r *http.Request, name string) {
	if !h.store.BucketExists(name) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB limit
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	if !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid JSON policy")
		return
	}
	if err := metadata.ValidateBucketPolicy(body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid policy: "+err.Error())
		return
	}
	// The same refusal as S3 PutBucketPolicy: with BlockPublicPolicy on, a
	// public policy is not stored, where it would publish the bucket the
	// moment the block was turned off.
	if pab, err := h.store.GetPublicAccessBlock(name); err == nil && pab != nil && pab.BlockPublicPolicy && metadata.BucketPolicyIsPublic(body) {
		writeError(w, http.StatusForbidden, "the bucket's Public Access Block (BlockPublicPolicy) refuses a public policy")
		return
	}

	if err := h.store.PutBucketPolicy(name, body); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set policy")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *APIHandler) handlePutBucketQuota(w http.ResponseWriter, r *http.Request, name string) {
	if !h.store.BucketExists(name) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	var req quotaRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := h.store.UpdateBucketQuota(name, req.MaxSizeBytes, req.MaxObjects); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update quota")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// mayReadBucketPolicy reports whether the console caller may see the bucket
// policy: the admin, or a user allowed s3:GetBucketPolicy on the bucket.
func (h *APIHandler) mayReadBucketPolicy(r *http.Request, bucket string) bool {
	user, err := h.authenticateUser(r)
	if err != nil {
		return false
	}
	return h.authorizeConsoleAction(r, user, consoleAction{action: "s3:GetBucketPolicy", bucket: bucket}) == nil
}

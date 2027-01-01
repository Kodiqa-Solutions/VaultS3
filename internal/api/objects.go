package api

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/search"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

type objectListItem struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	LastModified string `json:"lastModified"`
	ContentType  string `json:"contentType"`
	IsPrefix     bool   `json:"isPrefix"` // true = "folder"
}

type objectListResponse struct {
	Objects   []objectListItem `json:"objects"`
	Truncated bool             `json:"truncated"`
	Prefix    string           `json:"prefix"`
	// NextStartAfter is the continuation cursor (the last flat object key in this
	// page). Pass it back as ?startAfter= to fetch the next page. It is the last
	// *flat* key rather than the last displayed item, so folder roll-ups don't
	// corrupt the cursor.
	NextStartAfter string `json:"nextStartAfter,omitempty"`
}

type uploadResult struct {
	Key         string `json:"key"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	Error       string `json:"error,omitempty"` // set when this file failed to store
}

func (h *APIHandler) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	prefix := r.URL.Query().Get("prefix")
	startAfter := r.URL.Query().Get("startAfter")
	maxKeys := 200
	if mk := r.URL.Query().Get("maxKeys"); mk != "" {
		if v, err := strconv.Atoi(mk); err == nil && v > 0 && v <= 1000 {
			maxKeys = v
		}
	}

	// Server-side folder collapsing: the store returns folders (common prefixes)
	// directly and seeks past their contents, so a folder level shows up to maxKeys
	// FOLDERS per page regardless of how many objects each holds (issue #16
	// follow-up — folder-heavy buckets used to show only a handful per page).
	objects, prefixes, truncated, nextStartAfter, err := h.store.ListLatestObjectsDelimited(bucket, prefix, "/", startAfter, maxKeys)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list objects")
		return
	}

	writeJSON(w, http.StatusOK, objectListResponse{
		Objects:        toObjectListItems(objects, prefixes),
		Truncated:      truncated,
		Prefix:         prefix,
		NextStartAfter: nextStartAfter,
	})
}

func folderItem(folder metadata.CommonPrefixInfo) objectListItem {
	item := objectListItem{Key: folder.Prefix, IsPrefix: true}
	// Surface the folder's date (its directory marker or first child) so the
	// browser shows a real date instead of a blank (issue #35).
	if folder.LastModified > 0 {
		item.LastModified = time.Unix(folder.LastModified, 0).UTC().Format(time.RFC3339)
	}
	return item
}

func fileItem(obj metadata.ObjectMeta) objectListItem {
	return objectListItem{
		Key:          obj.Key,
		Size:         obj.Size,
		LastModified: time.Unix(obj.LastModified, 0).UTC().Format(time.RFC3339),
		ContentType:  obj.ContentType,
	}
}

// toObjectListItems renders a delimited listing the way the file browser shows
// it: folders first, then files.
func toObjectListItems(objects []metadata.ObjectMeta, prefixes []metadata.CommonPrefixInfo) []objectListItem {
	items := make([]objectListItem, 0, len(prefixes)+len(objects))
	for _, folder := range prefixes {
		items = append(items, folderItem(folder))
	}
	for _, obj := range objects {
		items = append(items, fileItem(obj))
	}
	return items
}

// searchScanPageSize is how many flat keys one store call walks while filtering
// a folder; searchMaxScanPages bounds a single request so a folder with a
// million children cannot pin a handler. The response's cursor lets the client
// continue where the scan stopped.
const (
	searchScanPageSize = 1000
	searchMaxScanPages = 20
)

// handleSearchObjects filters ONE folder level of a bucket — the direct
// children of ?prefix=, folders and files — against ?q=, using the same query
// grammar as the global search (case-insensitive substrings, AND of terms,
// tag:k=v, type:x and etag:x filters) and the same fields (name, content type,
// tags). Matching is on the child's own name, not the full key: in a/ the query
// "aa" finds a/aa-1 and a/aa-2 but not a/bb-1/aa.pdf.
//
// It walks the metadata store with the delimited listing cursor rather than
// the in-memory search index, so it is complete regardless of the index's
// entry cap and needs no admin privilege: the route is authorised as a listing
// of the bucket.
//
// The response is the same shape as the listing (objectListResponse).
// Truncated means the scan stopped before the folder's end — because the page
// filled OR because the per-request scan budget ran out — and NextStartAfter is
// where to resume; a page can therefore come back with few (even zero)
// matches and still be truncated.
func (h *APIHandler) handleSearchObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	q := search.ParseQuery(r.URL.Query().Get("q"))
	if q.IsEmpty() {
		writeError(w, http.StatusBadRequest, "query parameter 'q' is required")
		return
	}
	prefix := r.URL.Query().Get("prefix")
	cursor := r.URL.Query().Get("startAfter")
	maxKeys := 200
	if mk := r.URL.Query().Get("maxKeys"); mk != "" {
		if v, err := strconv.Atoi(mk); err == nil && v > 0 && v <= 1000 {
			maxKeys = v
		}
	}

	items := []objectListItem{}
	more := false // whether the folder has keys beyond the cursor when the scan stops
scan:
	for pages := 0; pages < searchMaxScanPages; pages++ {
		objects, prefixes, pageMore, next, err := h.store.ListLatestObjectsDelimited(bucket, prefix, "/", cursor, searchScanPageSize)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list objects")
			return
		}
		// Walk folders and files together in key order so that, when the page
		// fills mid-way, the cursor can point just past the last item returned
		// and nothing between it and the store's own cursor is skipped.
		candidates := mergeChildren(prefix, prefixes, objects)
		for i, c := range candidates {
			if !q.Match(c.text, c.contentType, c.etag, c.tags) {
				continue
			}
			items = append(items, c.item)
			if len(items) >= maxKeys {
				more = pageMore || i+1 < len(candidates)
				cursor = c.resumeAfter
				break scan
			}
		}
		more, cursor = pageMore, next
		if !more {
			break
		}
	}
	resp := objectListResponse{Objects: items, Truncated: more, Prefix: prefix}
	if more {
		resp.NextStartAfter = cursor
	}
	writeJSON(w, http.StatusOK, resp)
}

// searchCandidate is one direct child of the folder being filtered, with the
// haystack the query is matched against and the cursor that resumes after it.
type searchCandidate struct {
	item        objectListItem
	text        string // search.SearchText of the child's own name, type and tags
	contentType string
	etag        string
	tags        map[string]string
	resumeAfter string // startAfter that continues just past this child
}

// mergeChildren interleaves a page's folders and files back into key order.
// Both slices come sorted from the store; a folder sorts by its prefix. Folders
// have no content type, ETag or tags, so a type:/etag:/tag: filter never
// matches one — only files carry those. Plain terms see the child's name (not
// the full key), its content type and its tags, the same fields the global
// search index matches, so "prod" or "pdf" behaves the same in both places.
func mergeChildren(prefix string, prefixes []metadata.CommonPrefixInfo, objects []metadata.ObjectMeta) []searchCandidate {
	out := make([]searchCandidate, 0, len(prefixes)+len(objects))
	i, j := 0, 0
	for i < len(prefixes) || j < len(objects) {
		if j >= len(objects) || (i < len(prefixes) && prefixes[i].Prefix < objects[j].Key) {
			f := prefixes[i]
			i++
			name := strings.TrimSuffix(strings.TrimPrefix(f.Prefix, prefix), "/")
			out = append(out, searchCandidate{
				item:        folderItem(f),
				text:        search.SearchText("", name, "", nil),
				resumeAfter: f.Prefix + "\xff", // past every key under the folder
			})
			continue
		}
		o := objects[j]
		j++
		out = append(out, searchCandidate{
			item:        fileItem(o),
			text:        search.SearchText("", strings.TrimPrefix(o.Key, prefix), o.ContentType, o.Tags),
			contentType: o.ContentType,
			etag:        o.ETag,
			tags:        o.Tags,
			resumeAfter: o.Key,
		})
	}
	return out
}

func (h *APIHandler) handleDeleteObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}
	// In a cluster, delete the object data on the node that owns it.
	if h.clusterProxy != nil && h.clusterProxy(w, r, bucket, key) {
		return
	}

	if err := h.consoleDeleteObject(bucket, key); err != nil {
		writeError(w, deleteErrorStatus(err), err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Why a console delete did not happen. The status each maps to is what the
// single delete answers, and the message is what the bulk delete reports for
// the key.
var (
	errObjectNotFound = errors.New("not found")
)

// deleteLockedError means object lock refused the delete.
type deleteLockedError struct{ reason string }

func (e *deleteLockedError) Error() string { return "refused: " + e.reason }

// deleteNotRecordedError means a metadata write failed, so the delete must be
// reported as NOT done even if bytes are already gone: metadata is
// authoritative (issue #34).
type deleteNotRecordedError struct {
	op  string
	err error
}

func (e *deleteNotRecordedError) Error() string { return e.op + " failed: " + e.err.Error() }
func (e *deleteNotRecordedError) Unwrap() error { return e.err }

func deleteErrorStatus(err error) int {
	var locked *deleteLockedError
	switch {
	case errors.Is(err, errObjectNotFound):
		return http.StatusNotFound
	case errors.As(err, &locked):
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}

// consoleDeleteObject deletes one key the way the S3 DeleteObject does with no
// version id named, and is the only delete the dashboard performs, so the
// single and the bulk delete cannot drift apart again. The bulk delete used to
// remove the plain file and the metadata outright: on a versioned bucket that
// destroyed the object instead of writing a delete marker, and it ignored
// legal hold and retention altogether.
//
// On a versioned bucket a delete marker is written and nothing is destroyed,
// which is also why object lock does not apply there, as on S3. Otherwise the
// data goes, after the lock is checked.
func (h *APIHandler) consoleDeleteObject(bucket, key string) error {
	defer storage.LockCommit(bucket, key)()
	versioning, _ := h.store.GetBucketVersioning(bucket)
	read := h.store.GetObjectMetaConsistent
	if versioning == "Enabled" {
		read = h.store.GetObjectMeta // a delete marker removes nothing, locked or not
	}
	meta, err := read(bucket, key)
	if err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
		return fmt.Errorf("read the object's record: %w", err) // it may be locked
	}
	if err != nil || meta == nil || meta.DeleteMarker {
		return errObjectNotFound
	}
	if versioning == "Enabled" || meta.VersionID != "" {
		return h.writeConsoleDeleteMarker(bucket, key, meta)
	}

	if reason := objectLockReason(meta); reason != "" {
		return &deleteLockedError{reason: reason}
	}
	if h.beforeDelete != nil {
		h.beforeDelete(*meta)
	}
	// A record an earlier version stored under a key the server now refuses
	// ("./doc", ".vs/X/null") names another object's file. Only the record
	// goes; deleting the file would destroy that other object, past its lock.
	//
	// The record goes first and the bytes after, as for an S3 delete: a failed
	// metadata delete then leaves the object whole rather than listed with its
	// data gone. Bytes a failed engine delete leaves behind are an orphan for
	// the reclaim scan.
	if err := h.store.DeleteObjectMeta(bucket, key); err != nil {
		return &deleteNotRecordedError{op: "DeleteObjectMeta", err: err}
	}
	if storage.KeyProblem(key) != "" {
		slog.Warn("deleting the record of a key this server no longer accepts, keeping the file it named", "bucket", bucket, "key", key)
	} else if err := h.engine.DeleteObject(bucket, key); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("could not remove the data of a deleted object, left for the reclaim scan", "bucket", bucket, "key", key, "error", err)
	}
	if storage.KeyProblem(key) == "" {
		h.reapElsewhere(bucket, key, "")
	}
	if h.onReplication != nil {
		h.onReplication("s3:ObjectRemoved:Delete", bucket, key, 0, "", "")
	}
	return nil
}

// writeConsoleDeleteMarker hides the object behind a delete marker and keeps
// every version. Each write is checked: these used to be discarded, so a
// failed marker reported success while the object stayed listed.
func (h *APIHandler) writeConsoleDeleteMarker(bucket, key string, current *metadata.ObjectMeta) error {
	if err := h.demoteLatest(current); err != nil {
		return &deleteNotRecordedError{op: "demote previous version", err: err}
	}
	dm := metadata.ObjectMeta{
		Bucket: bucket, Key: key, VersionID: h.nextVersionID(bucket, key),
		DeleteMarker: true, IsLatest: true, LastModified: time.Now().UTC().Unix(),
	}
	if err := h.store.PutObjectVersion(dm); err != nil {
		return &deleteNotRecordedError{op: "write delete marker", err: err}
	}
	if err := h.store.PutObjectMeta(dm); err != nil {
		return &deleteNotRecordedError{op: "write delete marker", err: err}
	}
	if h.onReplication != nil {
		h.onReplication("s3:ObjectRemoved:Delete", bucket, key, 0, "", dm.VersionID)
	}
	return nil
}

// demoteLatest records the current latest object as a non-latest version
// before something replaces it. An object written before its bucket was
// versioned carries no version id, and it used to be skipped here, so the new
// latest pointer overwrote the only record naming it and its bytes became an
// orphan for the reclaim scan to delete. It is adopted as the "null" version
// instead, the way the S3 delete path does, and its bytes stay at the plain
// object path where getVersionData looks for them.
func (h *APIHandler) demoteLatest(current *metadata.ObjectMeta) error {
	if current == nil {
		return nil
	}
	if current.VersionID != "" || current.DeleteMarker {
		// PutObjectVersion marks it no longer the latest, with the new one.
		// Writing its record back as read here undid a lock set on it since.
		return nil
	}
	// An object from before versioning becomes the "null" version, with its
	// record as it is now.
	fresh, err := h.store.GetObjectMetaConsistent(current.Bucket, current.Key)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.VersionID != "" {
		return nil
	}
	old := *fresh
	old.VersionID = nullVersionID
	old.IsLatest = false
	return h.store.PutObjectVersion(old)
}

// nullVersionID is the version id S3 gives an object stored before its bucket
// was versioned. Its bytes live at the plain object path, not under .vs/.
const nullVersionID = "null"

// objectLockReason says why object lock forbids destroying a version, or ""
// when nothing does. It mirrors the S3 path's check.
func objectLockReason(meta *metadata.ObjectMeta) string {
	if meta.LegalHold {
		return "object is under legal hold"
	}
	if meta.RetentionMode != "" && meta.RetentionUntil > 0 && time.Now().UTC().Unix() < meta.RetentionUntil {
		return fmt.Sprintf("object is under %s retention until %s", meta.RetentionMode,
			time.Unix(meta.RetentionUntil, 0).UTC().Format(time.RFC3339))
	}
	return ""
}

// getLatestObject returns a reader for an object's current content, resolving the
// latest version when the bucket is versioned (data then lives under .vs/, not
// at the plain key path).
func (h *APIHandler) getLatestObject(bucket, key string) (io.ReadCloser, int64, *metadata.ObjectMeta, error) {
	// A key with no record is not an object, whatever is on disk at its
	// path: read without one, "%2E/secret/doc" (a dot the URL does not
	// redirect) served secret/doc past the policy written for it, and
	// ".vs/k/<id>" served a deleted version.
	meta, err := h.store.GetObjectMetaConsistent(bucket, key)
	if errors.Is(err, metadata.ErrShardUnavailable) {
		return nil, 0, nil, err // it may well exist
	}
	if meta == nil || meta.DeleteMarker {
		return nil, 0, meta, errObjectNotFound
	}
	r, sz, err := h.openData(meta)
	if err == nil && sz == 0 && meta.Size > 0 && storage.IsDirMarker(key) {
		_ = r.Close()
		return nil, 0, meta, errors.New("the content of this folder name was stored by an older version and cannot be read")
	}
	return r, sz, meta, err
}

// openData opens the data of the object or version meta describes. On a cluster
// this node may not have it, or still have what it replaced: the dashboard looked
// only here, and answered "not found" for objects the S3 API served.
func (h *APIHandler) openData(meta *metadata.ObjectMeta) (io.ReadCloser, int64, error) {
	if h.openObject == nil {
		return h.getVersionData(meta.Bucket, meta.Key, meta.VersionID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return h.openObject(ctx, *meta)
}

// getVersionData opens the bytes of one version. The "null" version names an
// object stored before its bucket was versioned, whose bytes are at the plain
// object path rather than under .vs/, so a lookup as a version finds nothing.
func (h *APIHandler) getVersionData(bucket, key, versionID string) (io.ReadCloser, int64, error) {
	if versionID == "" {
		return h.engine.GetObject(bucket, key)
	}
	r, sz, err := h.engine.GetObjectVersion(bucket, key, versionID)
	if err != nil && versionID == nullVersionID {
		return h.engine.GetObject(bucket, key)
	}
	return r, sz, err
}

func (h *APIHandler) handleDownload(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}
	// In a cluster, the object's data lives on the node that owns it — fetch from there.
	if h.clusterProxy != nil && h.clusterProxy(w, r, bucket, key) {
		return
	}

	// A key the server refuses names another object's file ("./secret/doc"
	// is secret/doc), even where an earlier version left a record for it.
	if validateObjectKey(key) != nil {
		writeError(w, http.StatusNotFound, "object not found")
		return
	}
	reader, size, meta, err := h.getLatestObject(bucket, key)
	if err != nil {
		if h.openObject != nil && !errors.Is(err, errObjectNotFound) {
			slog.Warn("dashboard: an object's data could not be read", "bucket", bucket, "key", key, "error", err)
			writeError(w, http.StatusServiceUnavailable, "the object's data is not available at the moment, try again")
			return
		}
		writeError(w, http.StatusNotFound, "object not found")
		return
	}
	defer reader.Close()

	// Set content type from metadata
	ct := "application/octet-stream"
	if meta != nil && meta.ContentType != "" {
		ct = meta.ContentType
	}

	// Extract filename from key
	filename := filepath.Base(key)

	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	// Sanitize filename: remove quotes and control characters to prevent header injection
	safeName := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 32 {
			return '_'
		}
		return r
	}, filename)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
	io.Copy(w, reader)
}

func (h *APIHandler) handleUpload(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}
	if h.space.Low() {
		writeError(w, http.StatusInsufficientStorage, "the server does not have enough free disk space; delete objects or add space")
		return
	}

	// Stream each file part straight to storage. ParseMultipartForm buffered the
	// whole request body to a temp file first, which fails for very large uploads
	// when the temp dir fills (issue #26). A MultipartReader streams part by part,
	// so a 100GB file needs no temp space and is not copied twice.
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read upload")
		return
	}

	prefix := r.URL.Query().Get("prefix")
	versioning, _ := h.store.GetBucketVersioning(bucket)
	user, _ := h.authenticateUser(r)
	var results []uploadResult
	var anyFailed, anyDenied, anyOverQuota, anyNoSpace bool

	// fail records a per-file failure: it logs the real reason (uploads used to
	// swallow write errors silently and still return 200, so a full disk or a
	// permission error surfaced only as a blank "upload failed" with no logs —
	// issue #26) and reports it back to the client.
	fail := func(key string, err error) {
		// Over quota is the caller's answer, not a server failure: 403
		// QuotaExceeded, as on the S3 API, and not logged as an error.
		if errors.Is(err, errUploadQuota) {
			results = append(results, uploadResult{Key: key, Error: errUploadQuota.Error()})
			anyOverQuota = true
			return
		}
		var refused *ownerRefusal
		if errors.As(err, &refused) {
			results = append(results, uploadResult{Key: key, Error: refused.msg})
			anyDenied = true
			return
		}
		if storage.IsNoSpace(err) {
			results = append(results, uploadResult{Key: key, Error: "not enough free disk space on the server"})
			anyNoSpace = true
			return
		}
		slog.Error("dashboard upload failed", "bucket", bucket, "key", key, "error", err)
		results = append(results, uploadResult{Key: key, Error: err.Error()})
		anyFailed = true
	}

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed to read upload part")
			return
		}
		// part.FileName() applies filepath.Base, which strips the directory and
		// flattens folder uploads. Read the raw filename from Content-Disposition
		// so a relative path (webkitRelativePath) is preserved as the object key.
		// validateObjectKey below blocks any ".." traversal.
		filename := part.FileName()
		if _, params, perr := mime.ParseMediaType(part.Header.Get("Content-Disposition")); perr == nil {
			if raw := params["filename"]; raw != "" {
				filename = strings.TrimLeft(strings.ReplaceAll(raw, "\\", "/"), "/")
			}
		}
		if filename == "" {
			part.Close() // a plain form field, not a file
			continue
		}

		key := prefix + filename
		if exact := r.URL.Query().Get("key"); exact != "" && user == "admin" {
			key = exact // forwarded by the node that authorized it (forwardUpload)
		}
		if err := validateNewObjectKey(key); err != nil {
			part.Close()
			continue
		}

		// The route gate checked PutObject on the bucket wildcard, which a Deny
		// on one prefix does not touch, so a user allowed b/* but denied
		// b/secret/* could still write under secret/. Each file is checked under
		// its own key, prefix included.
		if err := h.authorizeConsoleAction(r, user, consoleAction{action: "s3:PutObject", bucket: bucket, key: key}); err != nil {
			part.Close()
			results = append(results, uploadResult{Key: key, Error: err.Error()})
			anyDenied = true
			continue
		}

		// Detect content type up front.
		ct := part.Header.Get("Content-Type")
		if ct == "" || ct == "application/octet-stream" {
			if detected := mime.TypeByExtension(filepath.Ext(key)); detected != "" {
				ct = detected
			} else {
				ct = "application/octet-stream"
			}
		}

		// In a cluster, place each file on the node that owns its key (by hash
		// ring) so the data lands where an S3 GET will look for it. The owner
		// stores it and records the metadata (which replicates via Raft).
		// When one cannot be reached and nothing of the file was sent, the next
		// one gets it. It is not stored on a node that is not to hold it, where
		// the others would not look for it.
		if h.clusterOwners != nil && r.Header.Get(forwardedByHeader) == "" {
			sent := &countingReader{r: part}
			var written int64
			var ferr error
			here := false
			for _, addr := range h.clusterOwners(bucket, key) {
				if here = addr == ""; here {
					break
				}
				written, ferr = h.forwardUpload(r, addr, bucket, key, ct, sent)
				var refused *ownerRefusal
				if ferr == nil || sent.n > 0 || errors.As(ferr, &refused) {
					break
				}
				slog.Warn("dashboard: the node a file belongs on cannot be reached", "bucket", bucket, "key", key, "error", ferr)
			}
			if !here {
				part.Close()
				if ferr != nil {
					fail(key, ferr)
					continue
				}
				results = append(results, uploadResult{Key: key, Size: written, ContentType: ct})
				continue
			}
		}

		// Held to the bucket's quota as an S3 upload is. Dashboard uploads
		// never were, so a user allowed to upload could fill the disk past
		// any quota.
		limit, qerr := h.uploadQuota(bucket, key, versioning)
		if qerr != nil {
			part.Close()
			fail(key, qerr)
			continue
		}

		// Without versioning, or suspended, an upload replaces the current
		// object (the null version), so object lock has to refuse it, as it
		// refuses an S3 PUT. Dashboard uploads never checked, so a locked
		// object could be overwritten from the dashboard.
		current, reason, merr := h.replacedByUpload(bucket, key, versioning)
		if merr != nil {
			part.Close()
			fail(key, fmt.Errorf("read the object lock: %w", merr))
			continue
		}
		if reason != "" {
			part.Close()
			results = append(results, uploadResult{Key: key, Error: "AccessDenied: " + reason})
			anyDenied = true
			continue
		}
		var body io.Reader = part
		if limit >= 0 {
			body = &quotaReader{r: part, left: limit}
		}
		// Looked at again once the body is here, which can take long, now with
		// the key's commit lock, held until the record is written.
		var commit storage.CommitHold
		mayReplace := storage.Patiently(func() error {
			// The data's place and its record's shape follow the versioning read
			// when the upload began. Turned on since, by a delete or another
			// upload meanwhile, a record with no version id replaced the latest
			// pointer and the adopted null version was given these bytes. Under
			// the commit lock, read after replacedByUpload has caught up with the
			// cluster, a change refuses the upload before anything is replaced;
			// one after it finds this object recorded.
			_, reason, err := h.replacedByUpload(bucket, key, versioning)
			if err == nil && reason != "" {
				err = errors.New("AccessDenied: " + reason)
			}
			if err != nil {
				return err
			}
			now, err := h.store.GetBucketVersioning(bucket)
			if errors.Is(err, metadata.ErrShardUnavailable) {
				return err
			}
			if err == nil && now != versioning {
				return errors.New("the bucket's versioning changed during the upload, please retry")
			}
			return nil
		}, func(err error) bool { return errors.Is(err, metadata.ErrShardUnavailable) })
		checked := storage.NewBodyCheck(body, -1, func() error {
			commit.Take(bucket, key)
			return mayReplace()
		})
		body = checked

		if versioning != "Enabled" && storage.IsDirMarker(key) {
			// A folder has no file to keep content in.
			var one [1]byte
			n, err := io.ReadFull(body, one[:])
			if n > 0 {
				err = errors.New("a name ending in / is a folder and cannot hold data")
			}
			if err != io.EOF {
				commit.Release() // the read may have reached the end, and taken it
				part.Close()
				fail(key, err)
				continue
			}
		}

		now := time.Now().UTC().Unix()
		var written int64
		var etag string

		// size -1: the part is streamed, so its length is unknown up front; the
		// engine reports the actual bytes written.
		if versioning == "Enabled" || versioning == "Suspended" {
			// Versioned bucket: write a new version so the object has history
			// (and is snapshot/restore-able), mirroring the S3 PutObject path.
			// A suspended bucket writes the null version in place, as S3
			// does; it used to take the plain path, which left the null
			// version's bytes behind and listed a second null version.
			versionID := h.nextVersionID(bucket, key)
			if versioning == "Suspended" {
				versionID = nullVersionID
			}
			// Held from the file to its record, as an S3 upload holds it: a
			// delete from another node must not find the one without the other.
			stored := func() bool {
				defer storage.LockObjectKeyShared(bucket, storage.VersionLockKey(key, versionID))()
				defer commit.Release()
				written, etag, err = h.engine.PutObjectVersion(bucket, key, versionID, body, -1)
				part.Close()
				if err == nil {
					err = checked.Finish()
				}
				if err != nil {
					fail(key, err)
					return false
				}
				h.fileWritten(bucket, key, versionID, etag)
				meta := metadata.ObjectMeta{
					Bucket: bucket, Key: key, ContentType: ct, ETag: etag, Size: written,
					LastModified: now, VersionID: versionID, IsLatest: true,
				}
				err = metadata.ApplyDefaultRetention(h.store, &meta)
				if err == nil {
					err = h.recordNewLatestVersion(meta)
				}
				if err != nil {
					// The metadata writes used to be discarded and the file reported
					// stored. Bytes with no record are an orphan, which the reclaim
					// scan later deletes, so the upload is undone and reported failed.
					if derr := h.engine.DeleteObjectVersion(bucket, key, versionID); derr != nil {
						slog.Warn("could not remove the bytes of an upload whose metadata failed", "bucket", bucket, "key", key, "error", derr)
					}
					fail(key, err)
					return false
				}
				return true
			}()
			if !stored {
				continue
			}
			h.copyToReplicas(bucket, key, versionID, etag, written)
			// A null version from before versioning lived at the plain path;
			// the new null version replaces it.
			if versioning == "Suspended" && current != nil && current.VersionID == "" && !current.DeleteMarker {
				if derr := h.engine.DeleteObject(bucket, key); derr != nil {
					slog.Warn("could not remove the replaced pre-versioning copy", "bucket", bucket, "key", key, "error", derr)
				}
				h.reapElsewhere(bucket, key, "")
			}
			h.objectCreated(bucket, key, written, etag, versionID)
		} else {
			stored := func() bool {
				defer storage.LockObjectKeyShared(bucket, key)()
				defer commit.Release()
				written, etag, err = h.engine.PutObject(bucket, key, body, -1)
				part.Close()
				if err == nil {
					err = checked.Finish()
				}
				if err != nil {
					fail(key, err)
					return false
				}
				h.fileWritten(bucket, key, "", etag)
				meta := metadata.ObjectMeta{
					Bucket: bucket, Key: key, ContentType: ct, ETag: etag, Size: written, LastModified: now,
				}
				err = metadata.ApplyDefaultRetention(h.store, &meta)
				if h.beforeDelete != nil { // active-active
					metadata.CarryClock(h.store, &meta)
				}
				if err == nil {
					err = h.store.PutObjectMeta(meta)
				}
				if err != nil {
					// The plain path may have held an older object whose bytes are now
					// overwritten, so they cannot be restored. Removing the new bytes
					// at least keeps an object with no record from lingering, and the
					// failure is reported instead of a success.
					if derr := h.engine.DeleteObject(bucket, key); derr != nil {
						slog.Warn("could not remove the bytes of an upload whose metadata failed", "bucket", bucket, "key", key, "error", derr)
					}
					fail(key, fmt.Errorf("record metadata: %w", err))
					return false
				}
				return true
			}()
			if !stored {
				continue
			}
			h.copyToReplicas(bucket, key, "", etag, written)
			h.objectCreated(bucket, key, written, etag, "")
		}

		results = append(results, uploadResult{
			Key:         key,
			Size:        written,
			ContentType: ct,
		})
	}

	if results == nil {
		results = []uploadResult{}
	}
	// If any file failed to store, return 5xx so the dashboard shows a real failure
	// instead of a silent "success". Per-file reasons ride along in the results
	// (each failed entry carries an `error`), and were already logged above. A
	// file refused by policy alone answers 403.
	status := http.StatusOK
	switch {
	case anyFailed:
		status = http.StatusInternalServerError
	case anyNoSpace:
		status = http.StatusInsufficientStorage
	case anyDenied, anyOverQuota:
		status = http.StatusForbidden
	}
	writeJSON(w, status, results)
}

// replacedByUpload returns the key's current record and, if the upload would
// replace an object under lock, why it may not. In a suspended bucket that is the
// null version, which may sit below a newer version (then the latest pointer is
// not the one to check, as on the S3 path).
func (h *APIHandler) replacedByUpload(bucket, key, versioning string) (current *metadata.ObjectMeta, reason string, err error) {
	if versioning == "Enabled" {
		// Nothing is replaced, so there is no lock to be sure of.
		current, _ = h.store.GetObjectMeta(bucket, key)
		return current, "", nil
	}
	// Asked before anything is replaced: the object is not stored without a
	// default retention that cannot be read, and by then the old one is gone.
	if _, err := h.store.GetBucket(bucket); errors.Is(err, metadata.ErrShardUnavailable) {
		return nil, "", err
	}
	current, err = h.store.GetObjectMetaConsistent(bucket, key)
	replaced := current
	if err == nil && versioning == "Suspended" && current != nil && current.VersionID != "" && current.VersionID != nullVersionID {
		replaced, err = h.versionConsistent(bucket, key, nullVersionID)
	}
	if err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
		return nil, "", err
	}
	if err == nil && replaced != nil && !replaced.DeleteMarker {
		reason = objectLockReason(replaced)
	}
	return current, reason, nil
}

// recordNewLatestVersion writes the metadata of a freshly written version and
// makes it the latest. PutObjectVersion takes that mark from the version before
// it in the same transaction. When the pointer cannot be written the new record
// goes again, and the pointer, which says what is current (metadata.MarkCurrent),
// is as it was. Call it with the key's commit lock.
func (h *APIHandler) recordNewLatestVersion(meta metadata.ObjectMeta) error {
	current, err := h.store.GetObjectMetaConsistent(meta.Bucket, meta.Key)
	if err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
		current, err = h.store.GetObjectMeta(meta.Bucket, meta.Key) // adopted only after a consistent read (demoteLatest)
	}
	if err != nil {
		current = nil
	}
	if err := h.demoteLatest(current); err != nil {
		return fmt.Errorf("keep the previous object as a version: %w", err)
	}
	if err := h.store.PutObjectVersion(meta); err != nil {
		return fmt.Errorf("record version: %w", err)
	}
	if err := h.store.PutObjectMeta(meta); err != nil {
		if current != nil && current.VersionID == meta.VersionID {
			// The null version was replaced in place: there is none to go back to.
		} else if derr := metadata.DeleteVersion(h.store, meta.Bucket, meta.Key, meta.VersionID); derr != nil {
			slog.Warn("could not remove the record of a version whose latest pointer failed", "bucket", meta.Bucket, "key", meta.Key, "error", derr)
		}
		// The pointer never moved: the key still has its previous version.
		return fmt.Errorf("record latest pointer: %w", err)
	}
	return nil
}

// handleBulkDelete deletes multiple objects at once.
func (h *APIHandler) handleBulkDelete(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	var req struct {
		Keys []string `json:"keys"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.Keys) == 0 {
		writeError(w, http.StatusBadRequest, "no keys provided")
		return
	}
	if len(req.Keys) > 1000 {
		writeError(w, http.StatusBadRequest, "max 1000 keys per request")
		return
	}

	type deleteResult struct {
		Key     string `json:"key"`
		Deleted bool   `json:"deleted"`
		Error   string `json:"error,omitempty"`
	}
	var results []deleteResult
	user, _ := h.authenticateUser(r)

	for _, key := range req.Keys {
		// The keys come from the body, where nothing cleans them: "./doc"
		// named doc's file under another name, past its lock and its policy.
		if err := validateObjectKey(key); err != nil {
			results = append(results, deleteResult{Key: key, Error: err.Error()})
			continue
		}
		// The route gate checked DeleteObject on the bucket wildcard only, so a
		// Deny on a prefix inside the bucket never applied here.
		if err := h.authorizeConsoleAction(r, user, consoleAction{action: "s3:DeleteObject", bucket: bucket, key: key}); err != nil {
			results = append(results, deleteResult{Key: key, Error: err.Error()})
			continue
		}
		// In a cluster the object's data lives on the node that owns it, and the
		// single delete has always been sent there. The bulk delete removed only
		// what this node held.
		if handled, status, msg := h.proxyConsoleRequest(r, http.MethodDelete, bucket, "objects", key, nil); handled {
			switch {
			case status == http.StatusNoContent || status == http.StatusOK:
				results = append(results, deleteResult{Key: key, Deleted: true})
			case status == http.StatusNotFound:
				results = append(results, deleteResult{Key: key, Error: errObjectNotFound.Error()})
			default:
				results = append(results, deleteResult{Key: key, Error: fmt.Sprintf("owner node answered %d: %s", status, msg)})
			}
			continue
		}
		if err := h.consoleDeleteObject(bucket, key); err != nil {
			results = append(results, deleteResult{Key: key, Error: err.Error()})
			continue
		}
		results = append(results, deleteResult{Key: key, Deleted: true})
	}

	writeJSON(w, http.StatusOK, results)
}

// proxyConsoleRequest sends one per-object console request for a bulk route to
// the node that owns the object, with the caller's own session, so the owner
// authorizes it exactly as if the caller had asked it directly. It reports
// whether the request was handled elsewhere. When body is non-nil the owner's
// response body is streamed into it as it arrives, otherwise up to 1 KiB of it
// comes back as msg.
func (h *APIHandler) proxyConsoleRequest(r *http.Request, method, bucket, sub, key string, body *zipEntryWriter) (handled bool, status int, msg string) {
	if h.clusterProxy == nil {
		return false, 0, ""
	}
	req, err := http.NewRequestWithContext(r.Context(), method, "/", nil)
	if err != nil {
		return false, 0, ""
	}
	req.URL.Path = "/api/v1/buckets/" + bucket + "/" + sub + "/" + key
	req.Host = r.Host
	req.RemoteAddr = r.RemoteAddr
	req.TLS = r.TLS // aws:SecureTransport
	if auth := r.Header.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	} else if tok := r.URL.Query().Get("token"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if body != nil {
		if !h.clusterProxy(body, req, bucket, key) {
			return false, 0, ""
		}
		return true, body.statusCode(), body.errorText()
	}
	rec := httptest.NewRecorder()
	if !h.clusterProxy(rec, req, bucket, key) {
		return false, 0, ""
	}
	text := rec.Body.String()
	if len(text) > 1024 {
		text = text[:1024]
	}
	return true, rec.Code, strings.TrimSpace(text)
}

// zipEntryWriter receives one proxied download and streams it into the
// archive. The entry is created only once the owner answers 200, so a failed
// read leaves no empty file in the zip, and the start of an error answer is
// kept to explain the failure.
type zipEntryWriter struct {
	zw     *zip.Writer
	name   string
	header http.Header
	code   int
	entry  io.Writer
	errBuf []byte
	err    error
}

func (z *zipEntryWriter) Header() http.Header {
	if z.header == nil {
		z.header = http.Header{}
	}
	return z.header
}

func (z *zipEntryWriter) WriteHeader(code int) {
	if z.code != 0 {
		return
	}
	z.code = code
	if code == http.StatusOK {
		z.entry, z.err = z.zw.Create(z.name)
	}
}

func (z *zipEntryWriter) Write(p []byte) (int, error) {
	if z.code == 0 {
		z.WriteHeader(http.StatusOK)
	}
	if z.code != http.StatusOK {
		if room := 1024 - len(z.errBuf); room > 0 {
			if len(p) < room {
				room = len(p)
			}
			z.errBuf = append(z.errBuf, p[:room]...)
		}
		return len(p), nil
	}
	if z.err != nil {
		return 0, z.err
	}
	n, err := z.entry.Write(p)
	if err != nil {
		z.err = err
	}
	return n, err
}

func (z *zipEntryWriter) statusCode() int {
	if z.code == 0 {
		return http.StatusOK
	}
	return z.code
}

func (z *zipEntryWriter) errorText() string {
	if z.err != nil {
		return z.err.Error()
	}
	return strings.TrimSpace(string(z.errBuf))
}

// zipEntryName is the name an object is stored under in a zip download. A
// zip entry name may use only forward slashes and must not start with a drive
// letter, but a key may hold both: storage only splits keys on '/', so the key
// "..\..\Startup\x.bat" passed the zip slip check and was written as it is,
// and an extractor that treats '\' as a separator on Windows wrote it outside
// the folder. Backslashes become '_', and so does the colon of a leading drive
// letter, which leaves every '/'-separated segment a plain file name.
func zipEntryName(key string) string {
	name := strings.ReplaceAll(key, "\\", "_")
	if len(name) >= 2 && name[1] == ':' && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
		name = name[:1] + "_" + name[2:]
	}
	return name
}

// zipErrorsName is the archive entry that lists what could not be included.
const zipErrorsName = "errors.txt"

// handleDownloadZip streams multiple objects as a zip archive.
//
// Keys come from repeated ?key= parameters, or from ?keys= joined with commas,
// which cannot carry a key that itself contains a comma. Every key that could
// not be included is listed with its reason in an errors.txt entry. The archive
// used to skip such keys in silence and still answer 200, so a download that
// was missing files looked complete, which on a cluster was every key held by
// another node.
func (h *APIHandler) handleDownloadZip(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.BucketExists(bucket) {
		writeError(w, http.StatusNotFound, "bucket not found")
		return
	}

	keys := r.URL.Query()["key"]
	if keysParam := r.URL.Query().Get("keys"); keysParam != "" {
		keys = append(keys, strings.Split(keysParam, ",")...)
	}
	if len(keys) == 0 {
		writeError(w, http.StatusBadRequest, "no keys provided")
		return
	}
	if len(keys) > 1000 {
		writeError(w, http.StatusBadRequest, "max 1000 keys per request")
		return
	}
	user, _ := h.authenticateUser(r)

	// Sanitize bucket name for Content-Disposition header
	safeBucket := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 32 {
			return '_'
		}
		return r
	}, bucket)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-files.zip"`, safeBucket))

	zw := zip.NewWriter(w)
	defer zw.Close()

	var skipped []string
	skip := func(key, reason string) {
		skipped = append(skipped, key+": "+reason)
	}
	seen := make(map[string]bool, len(keys))
	names := make(map[string]string, len(keys))
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		// Validate key to prevent zip slip
		if err := validateObjectKey(key); err != nil {
			skip(key, err.Error())
			continue
		}
		if key == zipErrorsName {
			skip(key, "the name is reserved for this list")
			continue
		}
		// The route gate checked GetObject on the bucket wildcard only.
		if err := h.authorizeConsoleAction(r, user, consoleAction{action: "s3:GetObject", bucket: bucket, key: key}); err != nil {
			skip(key, err.Error())
			continue
		}
		// A name is held only by a key whose entry was written. Reserved
		// earlier, a denied or missing key took the name from a later key
		// that would have been included, and errors.txt named it as the
		// holder although it was not in the archive.
		name := zipEntryName(key)
		if other, taken := names[name]; taken {
			skip(key, fmt.Sprintf("its name in the archive, %q, is already used by %q", name, other))
			continue
		}
		entry := &zipEntryWriter{zw: zw, name: name}
		if handled, status, msg := h.proxyConsoleRequest(r, http.MethodGet, bucket, "download", key, entry); handled {
			if entry.entry != nil {
				names[name] = key
			}
			if status != http.StatusOK || entry.err != nil {
				skip(key, fmt.Sprintf("owner node answered %d: %s", status, msg))
			}
			continue
		}
		reader, _, _, err := h.getLatestObject(bucket, key)
		if err != nil {
			skip(key, "not found or unreadable on this node: "+err.Error())
			continue
		}
		fw, err := zw.Create(name)
		if err != nil {
			reader.Close()
			skip(key, err.Error())
			continue
		}
		names[name] = key
		if _, err := io.Copy(fw, reader); err != nil {
			skip(key, "read failed part way, the entry is incomplete: "+err.Error())
		}
		reader.Close()
	}
	if len(skipped) > 0 {
		if fw, err := zw.Create(zipErrorsName); err == nil {
			fmt.Fprintf(fw, "%d of the requested objects are missing from this archive:\n", len(skipped))
			for _, line := range skipped {
				fmt.Fprintln(fw, line)
			}
		}
	}
}

// errUploadQuota refuses a dashboard upload past the bucket's quota.
var errUploadQuota = errors.New("QuotaExceeded: the bucket's quota does not leave room for this file")

// uploadQuota is how many bytes a dashboard upload to key may write, or -1
// when the bucket has no size quota, and an error when its object count quota
// leaves no room. A write to an existing key in a bucket without versioning
// replaces it, so it is not one more object, as for an S3 PutObject.
func (h *APIHandler) uploadQuota(bucket, key, versioning string) (int64, error) {
	info, err := h.store.GetBucket(bucket)
	if err != nil || (info.MaxSizeBytes == 0 && info.MaxObjects == 0) {
		return -1, nil
	}
	var size, count int64
	stored := false
	if h.storedUsage {
		if st, err := h.store.BucketStoredUsage(bucket); err == nil {
			size, count, stored = st.Size, st.Count, true
		}
	}
	if !stored {
		size, count, _ = h.engine.BucketSize(bucket)
	}
	// An overwrite is not one more object, and gives back the replaced
	// file's size on disk (the quota counts bytes on disk, which a compressed
	// object's recorded size is not). A suspended bucket rewrites the null
	// version in place.
	if versioning != "Enabled" {
		if meta, merr := h.store.GetObjectMeta(bucket, key); merr == nil && meta != nil && !meta.DeleteMarker {
			switch {
			case h.storedUsage && (versioning == "" || meta.VersionID == "null" || meta.VersionID == ""):
				// A cluster's quota counts recorded sizes.
				count--
				size -= meta.Size
			case versioning == "":
				count--
				size -= h.plainFileSize(bucket, key)
			case meta.VersionID == "null":
				count--
				size -= regularFileSize(h.engine.ObjectPath(bucket, ".vs/"+key+"/null"))
			case meta.VersionID == "":
				count--
				size -= h.plainFileSize(bucket, key)
			}
		}
	}
	if info.MaxObjects > 0 && count >= info.MaxObjects {
		return 0, errUploadQuota
	}
	if info.MaxSizeBytes == 0 {
		return -1, nil
	}
	return max(0, info.MaxSizeBytes-size), nil
}

// quotaReader fails the read once more than left bytes arrive, so the engine
// abandons the write instead of storing past the quota.
type quotaReader struct {
	r    io.Reader
	left int64
}

func (q *quotaReader) Read(p []byte) (int, error) {
	n, err := q.r.Read(p)
	q.left -= int64(n)
	if q.left < 0 {
		return n, errUploadQuota
	}
	return n, err
}

// regularFileSize is the size on disk of a regular file at path, or 0, without
// following a symbolic link (the bucket's disk walk counts the link itself).
// plainFileSize is the size on disk of key's file, in the hot tier or, when
// it was moved there, the cold one, which a write drops.
func (h *APIHandler) plainFileSize(bucket, key string) int64 {
	if n := regularFileSize(h.engine.ObjectPath(bucket, key)); n > 0 || h.tieringMgr == nil {
		return n
	}
	return regularFileSize(h.tieringMgr.ColdObjectPath(bucket, key))
}

func regularFileSize(path string) int64 {
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		return fi.Size()
	}
	return 0
}

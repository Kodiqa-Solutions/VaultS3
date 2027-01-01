package s3

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// reqError is a refusal that carries the S3 error code, message and status it
// is answered with. It can travel through a storage engine as a read error, so a
// check made while the body streams reaches the client as itself rather than as
// an internal error.
type reqError struct {
	code   string
	msg    string
	status int
}

func (e *reqError) Error() string { return e.code + ": " + e.msg }

// writeReqError answers err if it is a reqError and reports whether it did.
func writeReqError(w http.ResponseWriter, err error) bool {
	var re *reqError
	if errors.As(err, &re) {
		writeS3Error(w, re.code, re.msg, re.status)
		return true
	}
	return false
}

// metaWriteError is a failed metadata write after the bytes were stored.
type metaWriteError struct {
	op  string
	err error
}

func (e *metaWriteError) Error() string { return e.op + ": " + e.err.Error() }
func (e *metaWriteError) Unwrap() error { return e.err }

// answerWriteError answers a failed writeObject.
func answerWriteError(w http.ResponseWriter, err error, bucket, key string) {
	if writeReqError(w, err) {
		return
	}
	var mw *metaWriteError
	if errors.As(err, &mw) {
		metaWriteFailed(w, mw.err, mw.op, bucket, key)
		return
	}
	writePutError(w, err)
}

// isMetaNotFound reports a metadata read that definitely found no record, as
// opposed to one that could not be answered. The stores report a missing record
// with an error rather than a sentinel, in the same words locally and from a
// remote shard, so the text is the signal.
func isMetaNotFound(err error) bool {
	if err == nil || errors.Is(err, metadata.ErrShardUnavailable) {
		return false
	}
	return strings.Contains(err.Error(), "not found")
}

// newObject is one object write: the bytes and the metadata the object should
// carry.
//
// Every path that creates or replaces an object goes through writeObject, so
// versioning, object lock and SSE-C apply the same way whichever request asked.
// CopyObject, CompleteMultipartUpload, the POST form upload and the Snowball
// import used to write the plain object path with no version id and no lock
// check: on a versioned bucket they overwrote the current object in place
// instead of adding a version, and on any bucket they replaced a COMPLIANCE
// locked object.
type newObject struct {
	bucket, key string
	body        io.Reader
	size        int64
	// meta is the template: content type, tags, user and HTTP metadata and
	// checksums. Identity, size, ETag, time and version are filled in here.
	meta metadata.ObjectMeta
	// ssec seals the object with a customer key. Refused on a versioned bucket.
	ssec *sseCustomerKey
	// digests, when set, is the streaming verifier PutObject reads the body
	// through. Its checksums are recorded on the object.
	digests *putDigests
	// bypassGovernance is an authorized request to replace an object under
	// GOVERNANCE retention.
	bypassGovernance bool
	// lockFrom is the request whose x-amz-object-lock-* headers apply. The
	// bucket's default retention applies either way.
	lockFrom *http.Request
	// etag replaces the engine's ETag, for a multipart object whose ETag is
	// the digest of its parts' digests.
	etag string
	// precondition, if set, has to hold for the write (If-Match and the like). It
	// is asked before the body is read and again before the object is replaced.
	precondition func() error
}

// writeObject stores o as the new current object of its key, the way the
// bucket's versioning state requires, and records its metadata.
func (h *ObjectHandler) writeObject(o newObject) (metadata.ObjectMeta, error) {
	// A request that carries the caller's identity is authorized for the
	// lock it asks for; a multipart upload's was authorized when it began.
	if o.lockFrom != nil {
		id, _ := identityFrom(o.lockFrom)
		if re := h.lockHeadersProblem(o.lockFrom, o.bucket, o.key, id != nil); re != nil {
			return metadata.ObjectMeta{}, re
		}
	}
	versioning, verr := h.store.GetBucketVersioning(o.bucket)
	versioned := versioning == "Enabled" || versioning == "Suspended"
	if o.ssec != nil && versioned {
		return metadata.ObjectMeta{}, &reqError{"NotImplemented", "SSE-C is not yet supported on versioned buckets", http.StatusNotImplemented}
	}

	// Enabled versioning adds a version and replaces nothing, which S3 allows
	// on a locked object. The other two states replace a version in place, so a
	// lock on it has to refuse the write, as a delete would be refused.
	mayWrite := func() error {
		// Asked before anything is replaced: an object is not stored without a
		// default retention that cannot be read.
		if _, err := h.store.GetBucket(o.bucket); errors.Is(err, metadata.ErrShardUnavailable) {
			return &reqError{"ServiceUnavailable", "The bucket's settings could not be read, please retry", http.StatusServiceUnavailable}
		} else if err != nil && !h.store.BucketExists(o.bucket) {
			// Deleted while the body was arriving. Asked again under the commit
			// lock, which a bucket delete waits for: the object is not put in
			// place, so neither its file nor its record outlives the bucket.
			return &reqError{"NoSuchBucket", "The specified bucket does not exist", http.StatusNotFound}
		}
		if o.precondition != nil {
			if err := o.precondition(); err != nil {
				return err
			}
		}
		if versioning == "Enabled" {
			return nil
		}
		return h.checkReplaceLock(o.bucket, o.key, versioning, o.bypassGovernance)
	}
	if err := mayWrite(); err != nil {
		return metadata.ObjectMeta{}, err
	}
	if storage.IsDirMarker(o.key) && versioning != "Enabled" {
		// It has no file to keep a body in. Without versioning the content was
		// always dropped, and clients that send some expect a 200. A suspended
		// bucket used to keep it, in the file of the object "a", so there it is
		// refused and not lost without a word.
		first := make([]byte, 1)
		if n, _ := io.ReadFull(o.body, first); n > 0 {
			if versioning == "Suspended" {
				return metadata.ObjectMeta{}, &reqError{"InvalidRequest", "A key ending in / is a folder and cannot hold data in a bucket with versioning suspended", http.StatusBadRequest}
			}
			slog.Warn("the content of a folder name is not kept in a bucket without versioning", "bucket", o.bucket, "key", o.key)
			o.body = io.MultiReader(bytes.NewReader(first), o.body)
		}
	}
	// And again once the body is here, which can take long, now with the key's
	// commit lock: from then until the record is written nobody else deletes the
	// object, or changes its lock or tags.
	var commit storage.CommitHold
	defer commit.Release()
	finalCheck := storage.Patiently(func() error {
		// Where the data goes and the shape of its record follow the versioning
		// read when the write began. Turned on since, by a delete or another
		// upload meanwhile, a record with no version id replaced the latest
		// pointer: the delete marker or newer version was hidden, and the null
		// version adopted from the old object was given this write's bytes.
		// Read again here, under the commit lock and after mayWrite has caught
		// up with the cluster, a change refuses the write before anything is
		// replaced; one after it finds this object recorded, as one from before
		// the change.
		if err := mayWrite(); err != nil {
			return err
		}
		now, err := h.store.GetBucketVersioning(o.bucket)
		if errors.Is(err, metadata.ErrShardUnavailable) {
			return &reqError{"ServiceUnavailable", "The bucket's settings could not be read, please retry", http.StatusServiceUnavailable}
		}
		if err == nil && now != versioning {
			if verr != nil {
				return &reqError{"OperationAborted", "The bucket's versioning could not be read when the upload began, please retry", http.StatusConflict}
			}
			return &reqError{"OperationAborted", "The bucket's versioning changed during the upload, please retry", http.StatusConflict}
		}
		return nil
	}, func(err error) bool {
		var re *reqError
		return errors.As(err, &re) && re.status == http.StatusServiceUnavailable
	})
	body := storage.NewBodyCheck(o.body, o.size, func() error {
		commit.Take(o.bucket, o.key)
		return finalCheck()
	})
	o.body = body

	var versionID string
	var written int64
	var etag string
	var err error
	switch versioning {
	case "Enabled":
		versionID = h.nextVersionID(o.bucket, o.key)
		unlock := storage.LockObjectKeyShared(o.bucket, storage.VersionLockKey(o.key, versionID))
		defer unlock()
		written, etag, err = h.engine.PutObjectVersion(o.bucket, o.key, versionID, o.body, o.size)
	case "Suspended":
		// The null version is replaced in place, so a copy of the previous one
		// must not land after it (see the plain path below).
		versionID = nullVersionID
		unlock := storage.LockObjectKeyShared(o.bucket, storage.VersionLockKey(o.key, versionID))
		defer unlock()
		written, etag, err = h.engine.PutObjectVersion(o.bucket, o.key, versionID, o.body, o.size)
	default:
		// Held (shared) to the metadata commit: a replica copy of an older object,
		// arriving from another node, waits and then finds the new metadata.
		unlock := storage.LockObjectKeyShared(o.bucket, o.key)
		defer unlock()
		if o.ssec != nil {
			// SSE-C seals with the customer key in the same chunked streaming
			// format the encrypting engines use, so the body flows to the engine
			// a chunk at a time. `written` is the plaintext length.
			written, etag, err = ssecSealStream(o.ssec, o.body, o.size, func(sealed io.Reader, storedSize int64) (int64, string, error) {
				return h.engine.PutObject(o.bucket, o.key, sealed, storedSize)
			})
		} else {
			written, etag, err = h.engine.PutObject(o.bucket, o.key, o.body, o.size)
		}
	}
	if err != nil {
		// A check made inside the body reader failed the engine's own write, so
		// the engine discarded its temp file and the object that was there
		// before is untouched. Answer with the check's own error.
		if o.digests != nil && o.digests.failure != nil {
			return metadata.ObjectMeta{}, o.digests.failure
		}
		var re *reqError
		if errors.As(err, &re) {
			return metadata.ObjectMeta{}, re
		}
		return metadata.ObjectMeta{}, err
	}

	// An engine that stopped before the end of the body never ran the check.
	if err := body.Finish(); err != nil {
		return metadata.ObjectMeta{}, err
	}

	// The local file now holds this write, whatever happens to the metadata
	// next (see metadata.CopyIndex).
	if h.copies.Working() {
		recorded := etag
		if o.etag != "" {
			recorded = o.etag
		}
		h.copies.Record(o.bucket, o.key, versionID, recorded, storage.LocalCopySize(h.engine, o.bucket, o.key, versionID))
	}

	meta := o.meta
	if o.digests != nil {
		sums, verr := h.settleDigests(o.bucket, o.key, versionID, o.digests)
		if verr != nil {
			return metadata.ObjectMeta{}, verr
		}
		meta.ChecksumSHA256, meta.ChecksumCRC32, meta.ChecksumCRC32C, meta.ChecksumSHA1 = sums.SHA256, sums.CRC32, sums.CRC32C, sums.SHA1
		meta.ChecksumCRC64NVME = sums.CRC64NVME
	}

	now := time.Now().UTC()
	meta.Bucket = o.bucket
	meta.Key = o.key
	meta.ETag = etag
	if o.etag != "" {
		meta.ETag = o.etag
	}
	meta.Size = written
	meta.LastModified = now.Unix()
	meta.VersionID = ""
	meta.IsLatest = false
	meta.DeleteMarker = false
	if meta.ContentType == "" {
		meta.ContentType = "application/octet-stream"
	}
	if o.ssec != nil {
		meta.SSECustomerKeyMD5 = o.ssec.keyMD5
	}
	if err := h.applyObjectLock(o.lockFrom, &meta); err != nil {
		return metadata.ObjectMeta{}, &metaWriteError{"read the default retention", err}
	}

	// On a cluster the bucket can be deleted through another node after the
	// final check above. The metadata store then refuses the record, or undoes
	// it, and the write is answered as one into a bucket that does not exist.
	// It used to be answered 200 and the object was lost with the bucket. The
	// file just stored belongs to nothing, so it goes too.
	bucketGone := func(err error) error {
		if !metadata.IsNoSuchBucket(err) {
			return nil
		}
		var derr error
		if versionID != "" {
			derr = h.engine.DeleteObjectVersion(o.bucket, o.key, versionID)
		} else {
			derr = h.engine.DeleteObject(o.bucket, o.key)
		}
		if derr != nil {
			slog.Warn("could not remove the data of a write into a bucket deleted meanwhile",
				"bucket", o.bucket, "key", o.key, "error", derr)
		}
		return &reqError{"NoSuchBucket", "The specified bucket does not exist", http.StatusNotFound}
	}

	if !versioned {
		if h.beforeDelete != nil { // active-active
			metadata.CarryClock(h.store, &meta)
		}
		if err := h.store.PutObjectMeta(meta); err != nil {
			if re := bucketGone(err); re != nil {
				return metadata.ObjectMeta{}, re
			}
			return metadata.ObjectMeta{}, &metaWriteError{"PutObjectMeta", err}
		}
		if h.replicatePlacement != nil {
			h.replicatePlacement(o.bucket, o.key, "", meta.ETag, meta.Size) // copy data to replica-set peers (issue #37)
		}
		return meta, nil
	}

	meta.VersionID = versionID
	meta.IsLatest = true
	replacedPlain, err := h.demoteCurrent(o.bucket, o.key, versionID)
	if err != nil {
		if re := bucketGone(err); re != nil {
			return metadata.ObjectMeta{}, re
		}
		// Losing this write would leave two versions both claiming to be
		// latest, so the request fails rather than half-applying.
		return metadata.ObjectMeta{}, &metaWriteError{"demote previous version", err}
	}
	if err := h.store.PutObjectVersion(meta); err != nil {
		if re := bucketGone(err); re != nil {
			return metadata.ObjectMeta{}, re
		}
		return metadata.ObjectMeta{}, &metaWriteError{"PutObjectVersion", err}
	}
	if err := h.store.PutObjectMeta(meta); err != nil { // update "latest pointer"
		if re := bucketGone(err); re != nil {
			return metadata.ObjectMeta{}, re
		}
		return metadata.ObjectMeta{}, &metaWriteError{"PutObjectMeta", err}
	}
	// A version is copied to the other nodes of its replica set like an
	// unversioned object. It was not, so on a cluster every version lived on
	// the node that wrote it alone, whatever the replica count, and was lost
	// with that node's disk.
	if h.replicatePlacement != nil {
		h.replicatePlacement(o.bucket, o.key, versionID, meta.ETag, meta.Size)
	}
	if replacedPlain {
		// The object written before versioning was the null version and has just
		// been replaced by a new null version, which lives under .vs/. Its bytes
		// at the plain path are referenced by nothing any more.
		if err := h.engine.DeleteObject(o.bucket, o.key); err != nil {
			slog.Warn("could not remove the data of a replaced pre-versioning object",
				"bucket", o.bucket, "key", o.key, "error", err)
		}
		h.reapElsewhere(o.bucket, o.key, "")
	}
	return meta, nil
}

// demoteCurrent marks the key's current version as no longer the latest, before
// newVersionID takes its place.
//
// An object written before versioning was enabled carries no version id. It
// used to be skipped here, so the new version's latest pointer overwrote the
// only record of it and it was lost, with its bytes orphaned on disk. S3 calls
// it the "null" version, so it is adopted as one, exactly as writeDeleteMarker
// does. replacedPlain reports that the new version is itself the null version,
// which means such an object is being replaced rather than kept.
func (h *ObjectHandler) demoteCurrent(bucket, key, newVersionID string) (replacedPlain bool, err error) {
	old, gerr := h.store.GetObjectMetaConsistent(bucket, key)
	if gerr != nil && !isMetaNotFound(gerr) {
		return false, gerr // there may be a version to keep
	}
	if gerr != nil || old == nil {
		return false, nil
	}
	if old.VersionID == "" {
		if old.DeleteMarker {
			return false, nil
		}
		if newVersionID == nullVersionID {
			return true, nil
		}
		old.VersionID = nullVersionID
	} else {
		// PutObjectVersion marks it no longer the latest, in the transaction
		// that writes the new one. Writing the record back as read here undid a
		// retention or legal hold set on it since.
		return false, nil
	}
	old.IsLatest = false
	return false, h.store.PutObjectVersion(*old)
}

// checkReplaceLock refuses a write that would replace a locked version in place:
// the current object of an unversioned bucket, or the null version of a
// suspended one. Overwriting used to skip object lock entirely, so a COMPLIANCE
// locked object was replaced by any PUT.
func (h *ObjectHandler) checkReplaceLock(bucket, key, versioning string, bypassGovernance bool) error {
	versionID := ""
	if versioning == "Suspended" {
		versionID = nullVersionID
		// A null version written before versioning was turned on is still the
		// latest pointer with no version id, and that is where its lock lives.
		cur, err := h.store.GetObjectMetaConsistent(bucket, key)
		if err != nil && !isMetaNotFound(err) {
			return &reqError{"ServiceUnavailable", "The object lock state could not be read, please retry", http.StatusServiceUnavailable}
		}
		if err == nil && cur != nil && cur.VersionID == "" {
			versionID = ""
		}
	}
	return h.checkObjectLock(bucket, key, versionID, bypassGovernance)
}

// settleDigests finishes the streaming checks. They normally ran inside the
// body reader, where a failure stopped the engine before it replaced anything.
// An engine that stopped reading before the end of the body never let them run,
// so they run here instead, and the rejected bytes are removed the old way.
func (h *ObjectHandler) settleDigests(bucket, key, versionID string, d *putDigests) (objectChecksums, error) {
	// An engine that never read to the end (an empty body it did not read at
	// all) left the end checks undone. Reading on is cheap and bounded: any
	// byte past the declared length is itself a refusal.
	if !d.done && d.failure == nil && d.req != nil {
		var b [512]byte
		for i := 0; i < 64 && !d.done && d.failure == nil; i++ {
			if _, err := d.Read(b[:]); err != nil {
				break
			}
		}
	}
	// A check that failed only now, after the engine saved the object (the
	// engine ignored a failed read, or never read an empty body), still has
	// to take the object away. Checks normally fail inside the engine's read,
	// before anything is saved; see putDigests.Read.
	if d.failure != nil {
		h.removeRejected(bucket, key, versionID)
		return d.sums, d.failure
	}
	if d.done {
		return d.sums, nil
	}
	if d.req == nil {
		return objectChecksums{}, nil
	}
	sums, code, message, ok := d.verify(d.req)
	if ok {
		return sums, nil
	}
	h.removeRejected(bucket, key, versionID)
	return sums, &reqError{code, message, http.StatusBadRequest}
}

// removeRejected removes the data of an upload refused after the engine saved
// it, a last resort for an engine that saved without reading the whole body
// (the checks normally fail inside the engine's own read, before anything is
// saved). A new key has no metadata, so it is never served even if this fails.
// For an overwrite in a bucket without versioning, the engine already replaced
// the previous data, so it cannot be restored here.
func (h *ObjectHandler) removeRejected(bucket, key, versionID string) {
	var err error
	if versionID != "" {
		err = h.engine.DeleteObjectVersion(bucket, key, versionID)
	} else {
		err = h.engine.DeleteObject(bucket, key)
	}
	if err != nil {
		slog.Warn("could not remove the data of a rejected upload; it has no metadata so it is not served, run `vaults3-cli object verify --repair` to reclaim it",
			"bucket", bucket, "key", key, "version", versionID, "error", err)
	}
}

// quotaByteLimit is how many bytes an upload to bucket may add before it takes
// the bucket over its size quota, or -1 when nothing limits it.
func (h *ObjectHandler) quotaByteLimit(bucket string) int64 {
	info, err := h.store.GetBucket(bucket)
	if err != nil || info.MaxSizeBytes == 0 {
		return -1
	}
	currentSize, _ := bucketUsage(h.store, h.engine, h.storedUsage, bucket)
	// A bucket already past its quota (the quota was lowered) has no room,
	// not no limit: -1 means only "no quota". A negative remainder used to
	// be read as no limit by every streaming check, so such a bucket took
	// uploads of unknown length, form uploads and parts of any size.
	return max(0, info.MaxSizeBytes-currentSize)
}

// quotaByteLimitFor is quotaByteLimit for a write to key, which gives back
// the bytes on disk of the object it replaces (replacesObject).
func (h *ObjectHandler) quotaByteLimitFor(bucket, key string) int64 {
	limit := h.quotaByteLimit(bucket)
	if limit < 0 {
		return limit
	}
	if replaces, onDisk := h.replacesObject(bucket, key); replaces {
		limit += onDisk
	}
	return limit
}

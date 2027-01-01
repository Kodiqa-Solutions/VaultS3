package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

type Worker struct {
	store              metadata.StoreAPI
	engine             storage.Engine
	interval           time.Duration
	auditRetentionDays int
	// reap, if set (cluster mode), removes an expired object's data file from the
	// OTHER nodes. Expiry deletes the metadata through Raft, so the first node to
	// sweep hides the object from every other node's next sweep and their copies of
	// the data are stranded forever. Same leak as the multi-object delete had
	// (issue #47). Best-effort; correctness comes from metadata being authoritative.
	reap func(bucket, key, versionID string)
	// versionedExpiryWarned holds the bucket and rule pairs already reported
	// by warnVersionedExpiry.
	versionedExpiryWarned sync.Map
}

// SetReaper wires the cluster hook that drops an expired object's data on the
// other nodes. No-op single-node.
func (w *Worker) SetReaper(fn func(bucket, key, versionID string)) { w.reap = fn }

func (w *Worker) reapElsewhere(bucket, key, versionID string) {
	if w.reap != nil {
		w.reap(bucket, key, versionID)
	}
}

func NewWorker(store metadata.StoreAPI, engine storage.Engine, intervalSecs, auditRetentionDays int) *Worker {
	return &Worker{
		store:              store,
		engine:             engine,
		interval:           time.Duration(intervalSecs) * time.Second,
		auditRetentionDays: auditRetentionDays,
	}
}

func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	// Run once at startup
	w.scan()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.scan()
		}
	}
}

// matchRule checks if an object matches a lifecycle rule's filters.
func matchRule(rule *metadata.LifecycleRule, meta *metadata.ObjectMeta) bool {
	if rule.Prefix != "" && !strings.HasPrefix(meta.Key, rule.Prefix) {
		return false
	}
	if len(rule.TagFilter) > 0 {
		for k, v := range rule.TagFilter {
			if meta.Tags[k] != v {
				return false
			}
		}
	}
	if rule.ObjectSizeGreaterThan > 0 && meta.Size <= rule.ObjectSizeGreaterThan {
		return false
	}
	if rule.ObjectSizeLessThan > 0 && meta.Size >= rule.ObjectSizeLessThan {
		return false
	}
	return true
}

// warnVersionedExpiry logs, once per bucket and rule, that an Enabled rule
// with Expiration matches an object written while versioning was Enabled,
// which Expiration does not act on. It runs inside the store walk, so it
// makes no store call.
func (w *Worker) warnVersionedExpiry(cfg *metadata.LifecycleConfig, meta *metadata.ObjectMeta) {
	if meta.DeleteMarker {
		return
	}
	for i := range cfg.Rules {
		rule := &cfg.Rules[i]
		if rule.Status != "Enabled" || rule.ExpirationDays <= 0 || !matchRule(rule, meta) {
			continue
		}
		id := rule.ID
		if id == "" {
			id = "#" + strconv.Itoa(i+1)
		}
		if _, seen := w.versionedExpiryWarned.LoadOrStore(meta.Bucket+"\x00"+id, true); !seen {
			slog.Warn("lifecycle rule's Expiration does not apply to versioned objects in this bucket: objects written while versioning is Enabled are kept; use NoncurrentVersionExpiration for older versions, or delete current versions yourself",
				"bucket", meta.Bucket, "rule", id, "expiration_days", rule.ExpirationDays, "example_key", meta.Key)
		}
	}
}

func (w *Worker) scan() {
	now := time.Now().UTC().Unix()

	buckets, err := w.store.ListBuckets()
	if err != nil {
		slog.Error("lifecycle error listing buckets", "error", err)
		return
	}

	// Load lifecycle configs (supports both old single-rule and new multi-rule)
	configs := make(map[string]*metadata.LifecycleConfig)
	for _, b := range buckets {
		cfg, err := w.store.GetLifecycleConfig(b.Name)
		if err != nil || cfg == nil || len(cfg.Rules) == 0 {
			continue
		}
		configs[b.Name] = cfg
	}

	if len(configs) == 0 {
		w.pruneAndClean()
		return
	}

	var expired, noncurrentExpired, multipartAborted, deleteMarkersRemoved int

	// Versioning is resolved before any walk. ScanObjects and
	// ScanObjectVersions hold a store read transaction for the whole walk, and
	// a nested store call from inside the callback (this used to ask for the
	// bucket's versioning, delete metadata through Raft and reach other nodes
	// over the network, all mid-walk) deadlocks the store once a writer queues
	// behind it. So the walks only collect, and everything acts after them.
	versioning := make(map[string]string, len(configs))
	for name := range configs {
		v, err := w.store.GetBucketVersioning(name)
		if err != nil {
			slog.Error("lifecycle error reading bucket versioning, skipping bucket", "bucket", name, "error", err)
			continue
		}
		versioning[name] = v
	}

	// 1. Current object expiration (with size/tag filters, multiple rules)
	var candidates []metadata.ObjectMeta
	w.store.ScanObjects(func(meta metadata.ObjectMeta) bool {
		cfg, ok := configs[meta.Bucket]
		if !ok {
			return true
		}
		vs, ok := versioning[meta.Bucket]
		if !ok {
			return true
		}
		// Expiration leaves objects written while versioning is Enabled
		// alone. S3 would hide them behind a delete marker, but rules stored
		// before have never done that here, and starting to would make whole
		// buckets look deleted right after an upgrade. The rule is reported
		// instead, so it does not look as if it worked.
		if vs == "Enabled" && meta.VersionID != "" {
			w.warnVersionedExpiry(cfg, &meta)
			return true
		}
		for i := range cfg.Rules {
			rule := &cfg.Rules[i]
			if rule.Status != "Enabled" || !matchRule(rule, &meta) {
				continue
			}
			if rule.ExpirationDays > 0 && !meta.DeleteMarker &&
				meta.LastModified+int64(rule.ExpirationDays)*86400 <= now {
				candidates = append(candidates, meta)
				break
			}
		}
		return true
	})
	for _, snap := range candidates {
		if w.expireCurrent(snap, versioning[snap.Bucket], now) {
			expired++
		}
	}

	// 2. Noncurrent version expiration + max noncurrent versions + expired delete marker cleanup
	for bucketName, cfg := range configs {
		for i := range cfg.Rules {
			rule := &cfg.Rules[i]
			if rule.Status != "Enabled" {
				continue
			}

			hasNoncurrentExpiry := rule.NoncurrentVersionExpirationDays > 0
			hasMaxVersions := rule.MaxNoncurrentVersions > 0
			hasDeleteMarkerCleanup := rule.ExpiredObjectDeleteMarker

			if !hasNoncurrentExpiry && !hasMaxVersions && !hasDeleteMarkerCleanup {
				continue
			}

			// Group versions by key
			keyVersions := make(map[string][]metadata.ObjectMeta)
			w.store.ScanObjectVersions(func(meta metadata.ObjectMeta) bool {
				if meta.Bucket != bucketName {
					return true
				}
				if rule.Prefix != "" && !strings.HasPrefix(meta.Key, rule.Prefix) {
					return true
				}
				keyVersions[meta.Key] = append(keyVersions[meta.Key], meta)
				return true
			})

			for key, versions := range keyVersions {
				metadata.MarkCurrent(w.store, versions)
				// Newest first, the version marked latest at the top. Sorted
				// by LastModified alone, in whole seconds, two versions
				// written in the same second came out in any order, and the
				// first one is taken as the current version below, so the
				// real current version could be expired as noncurrent.
				sort.SliceStable(versions, func(a, b int) bool {
					if versions[a].IsLatest != versions[b].IsLatest {
						return versions[a].IsLatest
					}
					if versions[a].LastModified != versions[b].LastModified {
						return versions[a].LastModified > versions[b].LastModified
					}
					return versionNewer(versions[a].VersionID, versions[b].VersionID)
				})

				// Find noncurrent versions (not the latest)
				// A version becomes noncurrent when the next newer one is
				// written, so its noncurrent age counts from then, as on S3.
				// Counted from its own write time, an object that Expiration
				// had just hidden behind a delete marker was destroyed in the
				// same pass, the moment it became noncurrent.
				var noncurrent []metadata.ObjectMeta
				var noncurrentSince []int64
				for j, v := range versions {
					if j == 0 {
						continue // latest
					}
					noncurrent = append(noncurrent, v)
					noncurrentSince = append(noncurrentSince, versions[j-1].LastModified)
				}

				// A version is deleted at most once per pass, even when it is
				// both too old and beyond the version count.
				gone := make(map[string]bool)

				// Noncurrent version expiration by age
				if hasNoncurrentExpiry {
					cutoff := now - int64(rule.NoncurrentVersionExpirationDays)*86400
					for j, v := range noncurrent {
						if noncurrentSince[j] < cutoff && !gone[v.VersionID] && w.expireVersion(v, now) {
							gone[v.VersionID] = true
							noncurrentExpired++
						}
					}
				}

				// Max noncurrent versions
				if hasMaxVersions && len(noncurrent) > rule.MaxNoncurrentVersions {
					excess := noncurrent[rule.MaxNoncurrentVersions:]
					for _, v := range excess {
						if !gone[v.VersionID] && w.expireVersion(v, now) {
							gone[v.VersionID] = true
							noncurrentExpired++
						}
					}
				}

				// Expired delete marker cleanup: remove delete markers with no noncurrent versions
				if hasDeleteMarkerCleanup && len(versions) == 1 && versions[0].DeleteMarker {
					if err := w.removeLoneMarker(versions[0]); err != nil {
						slog.Error("lifecycle error removing expired delete marker", "bucket", bucketName, "key", key, "error", err)
						continue
					}
					deleteMarkersRemoved++
				}
			}
		}
	}

	// 3. Abort incomplete multipart uploads
	for bucketName, cfg := range configs {
		for i := range cfg.Rules {
			rule := &cfg.Rules[i]
			if rule.Status != "Enabled" || rule.AbortIncompleteMultipartDays <= 0 {
				continue
			}
			uploads, err := w.store.ListMultipartUploads(bucketName)
			if err != nil {
				continue
			}
			cutoff := now - int64(rule.AbortIncompleteMultipartDays)*86400
			for _, upload := range uploads {
				if upload.CreatedAt < cutoff {
					if rule.Prefix != "" && !strings.HasPrefix(upload.Key, rule.Prefix) {
						continue
					}
					if err := w.store.DeleteMultipartUpload(upload.UploadID); err != nil {
						slog.Error("lifecycle error aborting multipart upload", "upload", upload.UploadID, "error", err)
						continue
					}
					// Also remove the uploaded parts from disk, otherwise the
					// space they occupy is never reclaimed (deleting the metadata
					// alone leaves the part files behind). Mirrors the layout the
					// S3 AbortMultipartUpload handler uses.
					if safeUploadID(upload.UploadID) {
						os.RemoveAll(filepath.Join(w.engine.DataDir(), ".multipart", upload.UploadID))
					}
					multipartAborted++
				}
			}
		}
	}

	if expired > 0 {
		slog.Info("lifecycle deleted expired objects", "count", expired)
	}
	if noncurrentExpired > 0 {
		slog.Info("lifecycle deleted noncurrent versions", "count", noncurrentExpired)
	}
	if multipartAborted > 0 {
		slog.Info("lifecycle aborted incomplete multipart uploads", "count", multipartAborted)
	}
	if deleteMarkersRemoved > 0 {
		slog.Info("lifecycle removed expired delete markers", "count", deleteMarkersRemoved)
	}

	w.pruneAndClean()
}

// locked reports whether object lock forbids destroying this version: a legal
// hold, or retention (either mode) that has not run out. Lifecycle has no way to
// carry a governance bypass, so GOVERNANCE blocks it as well.
func locked(m *metadata.ObjectMeta, now int64) bool {
	return m.LegalHold || (m.RetentionMode != "" && m.RetentionUntil > now)
}

// sameObject reports whether cur is still the object the scan saw. A PUT that
// replaced the key after the scan read it gives it a new ETag or modification
// time (or version), and expiring by key would then destroy the new data.
func sameObject(snap, cur *metadata.ObjectMeta) bool {
	return cur.ETag == snap.ETag && cur.LastModified == snap.LastModified &&
		cur.VersionID == snap.VersionID && cur.DeleteMarker == snap.DeleteMarker
}

// expireCurrent expires the current object the scan found, if it is still the
// same object and not locked. Unversioned buckets delete it. In a bucket with
// versioning Enabled or Suspended the object is hidden behind a delete marker,
// as S3 does: Enabled keeps the object as the "null" version, Suspended replaces
// the null version with a null marker and its data goes.
func (w *Worker) expireCurrent(snap metadata.ObjectMeta, versioning string, now int64) bool {
	defer storage.LockCommit(snap.Bucket, snap.Key)()
	// Up to date with the cluster: this node may have been down when the object
	// was locked.
	cur, err := w.store.GetObjectMetaConsistent(snap.Bucket, snap.Key)
	if err != nil || cur == nil {
		return false // already gone, or looked at again on the next run
	}
	if !sameObject(&snap, cur) {
		return false // overwritten since the scan, so not this object any more
	}
	if locked(cur, now) {
		return false
	}
	// The versioning was read before the scan, which can take long. Turned on
	// since, the unversioned branch below destroyed an object S3 keeps as the
	// null version behind a delete marker. Read again here, under the commit
	// lock and after the consistent read above has caught up with the
	// cluster, a change leaves the object for the next run, which sees the
	// new state. Writers take the same lock, so one after this point finds
	// the object already expired.
	if vs, err := w.store.GetBucketVersioning(snap.Bucket); err != nil || vs != versioning {
		return false
	}

	switch versioning {
	case "Enabled", "Suspended":
		markerID := metadata.NewVersionID(cur.VersionID)
		var demote *metadata.ObjectMeta
		plainNull := false // a replaced pre-versioning object, whose bytes go after the marker
		if versioning == "Suspended" && (cur.VersionID == "" || cur.VersionID == "null") {
			// The null version is replaced, data included.
			markerID = "null"
			// The record goes before the bytes, which go only once nothing
			// names them (see expireVersion). A pre-versioning object is named
			// by the latest pointer until the marker below replaces it.
			if err := w.store.DeleteObjectVersion(cur.Bucket, cur.Key, "null"); err != nil {
				slog.Error("lifecycle error deleting object", "bucket", cur.Bucket, "key", cur.Key, "error", err)
				return false
			}
			if err := w.deleteVersionData(cur.Bucket, cur.Key, "null"); err != nil && !os.IsNotExist(err) {
				slog.Warn("lifecycle: could not remove the data of an expired object, left for the reclaim scan", "bucket", cur.Bucket, "key", cur.Key, "error", err)
			}
			plainNull = cur.VersionID == ""
		} else if cur.VersionID == "" {
			// The object stays as a noncurrent version: PutObjectVersion marks
			// it so below. One written before versioning was turned on has no
			// version id: S3 calls it "null", and its bytes stay at the
			// ordinary object path.
			d := *cur
			d.VersionID = "null"
			d.IsLatest = false
			demote = &d
		}
		if demote != nil {
			if err := w.store.PutObjectVersion(*demote); err != nil {
				slog.Error("lifecycle error writing delete marker", "bucket", cur.Bucket, "key", cur.Key, "error", err)
				return false
			}
		}
		dm := metadata.ObjectMeta{
			Bucket:       cur.Bucket,
			Key:          cur.Key,
			VersionID:    markerID,
			IsLatest:     true,
			DeleteMarker: true,
			LastModified: time.Now().UTC().Unix(),
		}
		if err := w.store.PutObjectVersion(dm); err != nil {
			slog.Error("lifecycle error writing delete marker", "bucket", cur.Bucket, "key", cur.Key, "error", err)
			return false
		}
		if err := w.store.PutObjectMeta(dm); err != nil {
			slog.Error("lifecycle error writing delete marker", "bucket", cur.Bucket, "key", cur.Key, "error", err)
			return false
		}
		if plainNull {
			if err := w.deleteData(cur.Bucket, cur.Key); err != nil && !os.IsNotExist(err) {
				slog.Warn("lifecycle: could not remove the data of an expired object, left for the reclaim scan", "bucket", cur.Bucket, "key", cur.Key, "error", err)
			}
			w.reapElsewhere(cur.Bucket, cur.Key, "")
		}
		if markerID == "null" {
			w.reapElsewhere(cur.Bucket, cur.Key, "null")
		}
		return true
	}

	// The record goes first: a failed metadata delete then leaves the object
	// whole for the next run, rather than listed with its data gone.
	if err := w.store.DeleteObjectMeta(cur.Bucket, cur.Key); err != nil {
		slog.Error("lifecycle error deleting object metadata", "bucket", cur.Bucket, "key", cur.Key, "error", err)
		return false
	}
	if err := w.deleteData(cur.Bucket, cur.Key); err != nil && !os.IsNotExist(err) {
		slog.Warn("lifecycle: could not remove the data of an expired object, left for the reclaim scan", "bucket", cur.Bucket, "key", cur.Key, "error", err)
	}
	w.reapElsewhere(cur.Bucket, cur.Key, "")
	return true
}

// removeLoneMarker removes a delete marker that is all that is left of a key,
// unless the key has been written again since the scan.
func (w *Worker) removeLoneMarker(dm metadata.ObjectMeta) error {
	defer storage.LockCommit(dm.Bucket, dm.Key)()
	cur, err := w.store.GetObjectMetaConsistent(dm.Bucket, dm.Key)
	if err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
		return err
	}
	if err == nil && cur != nil && cur.VersionID != dm.VersionID {
		return errors.New("the key was written again")
	}
	// The pointer goes with the last version.
	return w.store.DeleteObjectVersion(dm.Bucket, dm.Key, dm.VersionID)
}

// expireVersion permanently removes one noncurrent version, unless object lock
// protects it or it has changed since the scan. Engine and store failures are
// logged and the version is not counted, so a failed delete is never reported
// as done.
func (w *Worker) expireVersion(v metadata.ObjectMeta, now int64) bool {
	defer storage.LockCommit(v.Bucket, v.Key)()
	cur, err := metadata.VersionConsistent(w.store, v.Bucket, v.Key, v.VersionID)
	if err != nil || cur == nil {
		return false
	}
	if locked(cur, now) {
		return false
	}
	// The latest pointer is the authority on which version is current. A PUT
	// since the scan can have made this one current again (a "null" rewrite),
	// and the current version is never expired as noncurrent.
	latest, lerr := w.store.GetObjectMetaConsistent(v.Bucket, v.Key)
	if lerr != nil && !errors.Is(lerr, metadata.ErrRecordNotFound) {
		return false
	}
	if lerr == nil && latest != nil && latest.VersionID == v.VersionID {
		return false
	}
	// The record goes before the bytes. Removing the bytes first left, when
	// the metadata delete then failed (a shard with no leader), a version that
	// listed and answered HEAD with its data gone for good. Bytes a failure
	// leaves behind are an orphan the reclaim scan deletes.
	if err := w.store.DeleteObjectVersion(v.Bucket, v.Key, v.VersionID); err != nil {
		slog.Error("lifecycle error deleting noncurrent version", "bucket", v.Bucket, "key", v.Key, "version", v.VersionID, "error", err)
		return false
	}
	if !cur.DeleteMarker {
		if err := w.deleteVersionData(v.Bucket, v.Key, v.VersionID); err != nil && !os.IsNotExist(err) {
			slog.Warn("lifecycle: could not remove the data of an expired version, left for the reclaim scan", "bucket", v.Bucket, "key", v.Key, "version", v.VersionID, "error", err)
		}
		// A null version written before versioning was turned on keeps its
		// bytes at the ordinary object path, which DeleteObjectVersion does not
		// touch. That path holds no other version, because once versioning is
		// on new writes go under the versions directory.
		if v.VersionID == "null" {
			if lerr != nil || latest == nil || latest.VersionID != "" {
				if err := w.deleteData(v.Bucket, v.Key); err != nil && !os.IsNotExist(err) {
					slog.Warn("lifecycle: could not remove the data of an expired version, left for the reclaim scan", "bucket", v.Bucket, "key", v.Key, "version", v.VersionID, "error", err)
				}
			}
		}
	}
	w.reapElsewhere(v.Bucket, v.Key, v.VersionID)
	return true
}

func (w *Worker) pruneAndClean() {
	// Prune old audit entries
	if w.auditRetentionDays > 0 {
		cutoff := time.Now().UTC().AddDate(0, 0, -w.auditRetentionDays)
		pruned, err := w.store.PruneAuditEntries(cutoff)
		if err != nil {
			slog.Error("lifecycle error pruning audit entries", "error", err)
		} else if pruned > 0 {
			slog.Info("lifecycle pruned audit entries", "count", pruned)
		}
	}

	// Clean up expired STS keys
	deleted, err := w.store.DeleteExpiredAccessKeys()
	if err != nil {
		slog.Error("lifecycle error cleaning expired keys", "error", err)
	} else if deleted > 0 {
		slog.Info("lifecycle removed expired STS keys", "count", deleted)
	}
}

// safeUploadID guards the parts-directory removal against path traversal. Upload
// IDs are server-generated, but this is defense in depth before an os.RemoveAll.
func safeUploadID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`)
}

// versionNewer reports whether version ID a was written after b, for two
// versions with the same LastModified second. Version IDs begin with their
// nanosecond time; the null version (or no ID) counts as oldest.
func versionNewer(a, b string) bool {
	an, bn := a == "" || a == "null", b == "" || b == "null"
	if an || bn {
		return !an && bn
	}
	return a > b
}

// deleteData and deleteVersionData remove an expired object's bytes, except
// for a key the server no longer accepts. Such a record was left by an
// earlier version under a key like "./doc", which names another object's file:
// expiring it destroyed doc's data, past its legal hold. Only the record goes.
func (w *Worker) deleteData(bucket, key string) error {
	if msg := storage.KeyProblem(key); msg != "" {
		slog.Warn("lifecycle: expiring the record of a key this server no longer accepts, keeping the file it named", "bucket", bucket, "key", key)
		return nil
	}
	return w.engine.DeleteObject(bucket, key)
}

func (w *Worker) deleteVersionData(bucket, key, versionID string) error {
	if msg := storage.KeyProblem(key); msg != "" {
		slog.Warn("lifecycle: expiring the record of a key this server no longer accepts, keeping the file it named", "bucket", bucket, "key", key)
		return nil
	}
	return w.engine.DeleteObjectVersion(bucket, key, versionID)
}

package metadata

import (
	"errors"
	"fmt"
	"time"
)

// DeleteVersion deletes one version of a key. If it was the current one, the
// newest that is left becomes current.
//
// Store.DeleteObjectVersion promotes the last one in index order, which is the
// newest as long as every ID starts with its creation time. "null", the object
// from before versioning, sorts after all of them: deleting the newest version,
// or a delete marker, brought back the oldest content. That rule is part of the
// replicated log, and nodes that apply it differently during a rolling upgrade
// would disagree for good, so it stays and is corrected here, where the change
// is requested. Call it with the key's commit lock (storage.LockCommit).
func DeleteVersion(store StoreAPI, bucket, key, versionID string) error {
	before, err := store.GetObjectMetaConsistent(bucket, key)
	if err != nil && !errors.Is(err, ErrRecordNotFound) {
		return err
	}
	wasCurrent := err == nil && before != nil && before.VersionID == versionID
	if err := store.DeleteObjectVersion(bucket, key, versionID); err != nil {
		return err
	}
	if !wasCurrent || versionID == "null" {
		return nil // nothing was promoted, or not "null", the one out of turn
	}
	cur, err := store.GetObjectMetaConsistent(bucket, key)
	if err != nil || cur == nil || cur.VersionID != "null" {
		if errors.Is(err, ErrRecordNotFound) {
			err = nil // it was the last one
		}
		return err
	}
	newest, err := NewestVersion(store, bucket, key)
	if err != nil || newest == nil || newest.VersionID == cur.VersionID {
		return err
	}
	return store.SetLatestVersion(bucket, key, newest.VersionID)
}

// NewestVersion returns the version of a key created last, or nil.
func NewestVersion(store StoreAPI, bucket, key string) (*ObjectMeta, error) {
	var newest *ObjectMeta
	marker := " " // sorts before every version ID: start at the key's first
	for {
		// No prefix: the store would go on through the whole bucket for it.
		page, more, err := store.ListObjectVersions(bucket, "", key, marker, 100)
		if err != nil {
			return nil, err
		}
		for i := range page {
			v := &page[i]
			if v.Key != key {
				return newest, nil // past the key
			}
			if newest == nil || createdAfter(v, newest) {
				newest = v
			}
			marker = v.VersionID
		}
		if !more || len(page) == 0 {
			return newest, nil
		}
	}
}

// createdAfter compares two versions by creation time. The null version has only
// the second of its record, and gives way to an ID of the same second.
func createdAfter(a, b *ObjectMeta) bool {
	at, aok := VersionIDTime(a.VersionID)
	bt, bok := VersionIDTime(b.VersionID)
	switch {
	case aok && bok:
		return at > bt || at == bt && a.VersionID > b.VersionID
	case aok:
		return at/1e9 >= b.LastModified
	case bok:
		return a.LastModified > bt/1e9
	}
	return a.LastModified > b.LastModified
}

// MarkCurrent sets IsLatest on versions as a key's pointer has it. The mark in a
// version's own record can be out of date: SetLatestVersion moves the pointer
// alone, and writing the records of two versions back to match could undo a lock
// set, or bring back a version deleted, on another node at that moment.
//
// With sharded metadata the pointer may be on another node, and the marks are
// left as they are.
func MarkCurrent(store StoreAPI, versions []ObjectMeta) {
	if _, sharded := store.(interface {
		GetObjectVersionConsistent(bucket, key, versionID string) (*ObjectMeta, error)
	}); sharded {
		return
	}
	for i := 0; i < len(versions); {
		j := i + 1
		for j < len(versions) && versions[j].Key == versions[i].Key && versions[j].Bucket == versions[i].Bucket {
			j++
		}
		if cur, err := store.GetObjectMeta(versions[i].Bucket, versions[i].Key); err == nil && cur != nil {
			for k := i; k < j; k++ {
				versions[k].IsLatest = versions[k].VersionID == cur.VersionID
			}
		}
		i = j
	}
}

// VersionConsistent reads a version's record up to date with the cluster: from
// the leader of its shard, or here once this node has caught up.
func VersionConsistent(store StoreAPI, bucket, key, versionID string) (*ObjectMeta, error) {
	if c, ok := store.(interface {
		GetObjectVersionConsistent(bucket, key, versionID string) (*ObjectMeta, error)
	}); ok {
		return c.GetObjectVersionConsistent(bucket, key, versionID)
	}
	if b, ok := store.(interface{ ReadBarrier() error }); ok {
		if err := b.ReadBarrier(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrShardUnavailable, err)
		}
	}
	return store.GetObjectVersion(bucket, key, versionID)
}

// ApplyDefaultRetention gives a new object its bucket's default retention, if it
// has none of its own. Only S3 uploads did: what came in another way could be
// deleted at once from a bucket meant to keep everything.
//
// An error means it cannot be told whether there is one: the object must not be
// recorded without it.
func ApplyDefaultRetention(store StoreAPI, meta *ObjectMeta) error {
	if meta.RetentionMode != "" {
		return nil
	}
	b, err := store.GetBucket(meta.Bucket)
	if errors.Is(err, ErrShardUnavailable) {
		return err
	}
	if err != nil || b == nil {
		return nil
	}
	// On a cluster this node's copy can lag: a default set a moment ago through
	// another node was missing here, and the object was recorded without the
	// lock. Object lock needs versioning, so only a versioned bucket can have a
	// default this copy has not seen yet, and only its writes catch up first.
	if b.Versioning == "Enabled" || b.ObjectLockEnabled {
		if f, ok := store.(interface{ ReadBarrier() error }); ok {
			if err := f.ReadBarrier(); err != nil {
				return fmt.Errorf("%w: %v", ErrShardUnavailable, err)
			}
			b, err = store.GetBucket(meta.Bucket)
			if errors.Is(err, ErrShardUnavailable) {
				return err
			}
			if err != nil || b == nil {
				return nil
			}
		}
	}
	if b.DefaultRetentionMode == "" || b.DefaultRetentionDays <= 0 {
		return nil
	}
	meta.RetentionMode = b.DefaultRetentionMode
	meta.RetentionUntil = time.Now().UTC().Unix() + int64(b.DefaultRetentionDays)*86400
	return nil
}

// Locked reports whether object lock forbids destroying the object now.
func Locked(m *ObjectMeta) bool {
	return m.LegalHold || (m.RetentionMode != "" && m.RetentionUntil > time.Now().UTC().Unix())
}

// SameObject reports whether two records are of the same object, whatever was
// changed about its lock or tags since.
func SameObject(a, b *ObjectMeta) bool {
	return a.ETag == b.ETag && a.LastModified == b.LastModified && a.VersionID == b.VersionID && a.DeleteMarker == b.DeleteMarker
}

// CarryClock gives a record about to replace the key's current one its vector
// clock (active-active replication). Without it the new object looked older than
// a delete of the one it replaced. Call it with the key's commit lock.
func CarryClock(store StoreAPI, meta *ObjectMeta) {
	if cur, err := store.GetObjectMeta(meta.Bucket, meta.Key); err == nil && cur != nil && meta.VectorClock == nil && cur.VersionID == "" {
		meta.VectorClock = cur.VectorClock
	}
}

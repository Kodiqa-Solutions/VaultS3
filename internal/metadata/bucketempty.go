package metadata

import (
	"encoding/json"
	"strings"
)

// BucketHasData reports whether a bucket still holds anything that deleting it
// would destroy: a current object, a noncurrent version, or a delete marker.
//
// Bucket deletion used to decide this from a walk of the bucket's directory on
// disk. That walk skips .vs/, which is where every object in a versioning
// enabled bucket keeps its bytes, so such a bucket always looked empty and was
// removed with everything in it, objects under retention or legal hold
// included. The metadata store is the authority for what a bucket holds, and on
// a cluster it is the same on every node, where a directory walk sees only this
// node's share. An error is returned as is: a caller must refuse the delete
// rather than treat an unreadable store as an empty bucket.
//
// On a cluster node that is behind, its copy did not have an object written a
// moment earlier through another node yet, and the delete that followed went
// through the cluster and dropped that object's record everywhere (its data
// may not even be on this node's disk, so the disk check does not catch it).
// The node catches up first, one round trip to the leader per bucket delete.
// With sharded metadata the lists are answered by the shard's leader.
func BucketHasData(s StoreAPI, bucket string) (bool, error) {
	if _, sharded := s.(interface {
		GetObjectVersionConsistent(bucket, key, versionID string) (*ObjectMeta, error)
	}); !sharded {
		if b, ok := s.(interface{ ReadBarrier() error }); ok {
			if err := b.ReadBarrier(); err != nil {
				return false, err
			}
		}
	}
	latest, _, err := s.ListLatestObjects(bucket, "", "", 1)
	if err != nil {
		return false, err
	}
	if len(latest) > 0 {
		return true, nil
	}
	versions, _, err := s.ListObjectVersions(bucket, "", "", "", 1)
	if err != nil {
		return false, err
	}
	return len(versions) > 0, nil
}

// UnmarshalJSON reads an object record and repairs one known defect in it.
// Snowball imports and POST uploads before 5.0.0 stored LastModified in
// nanoseconds where every reader expects seconds, so those objects showed a
// date some 50 billion years ahead, which boto3 refuses to parse, and listing a
// bucket holding one failed outright. A seconds value stays below 1e12 until
// the year 33658, so anything larger is a nanosecond stamp.
func (m *ObjectMeta) UnmarshalJSON(data []byte) error {
	type plain ObjectMeta
	if err := json.Unmarshal(data, (*plain)(m)); err != nil {
		return err
	}
	if m.LastModified > 1e12 {
		m.LastModified /= 1e9
	}
	return nil
}

// QuoteETag puts the quotes S3 requires around an ETag that lacks them. An
// empty one, as on a delete marker, stays empty.
//
// Erasure coding stores the ETag of an object of a block or more without them,
// and every answer sent it on that way, so a client comparing ETags as strings
// saw the same object as changed. Records and the copies' notes keep the stored
// form, which nodes compare with each other, also with nodes of an earlier
// version during an upgrade: the quotes are added only where an ETag leaves for
// a client.
func QuoteETag(etag string) string {
	if etag == "" || strings.HasPrefix(etag, `"`) || strings.HasPrefix(etag, `W/"`) {
		return etag
	}
	return `"` + etag + `"`
}

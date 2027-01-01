package lifecycle

import (
	"errors"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// noLeaderStore is a store whose metadata deletes fail, as on a sharded
// cluster whose shard has no leader just after a node restarted.
type noLeaderStore struct {
	*walkGuardStore
}

var errShardNoLeader = errors.New("metadata shard unavailable: shard 0 has no leader")

func (s *noLeaderStore) DeleteObjectVersion(string, string, string) error { return errShardNoLeader }
func (s *noLeaderStore) DeleteObjectMeta(string, string) error            { return errShardNoLeader }

// dataEngine records which data the worker removed.
type dataEngine struct {
	mockEngine
	versions []string
}

func (e *dataEngine) DeleteObjectVersion(bucket, key, versionID string) error {
	e.versions = append(e.versions, bucket+"/"+key+"?"+versionID)
	return nil
}

// A noncurrent version whose record cannot be deleted keeps its data. It lost
// the data first, and the version then listed and answered HEAD with nothing
// behind it, which replica repair could never restore.
func TestNoncurrentExpiryKeepsDataWhenRecordDeleteFails(t *testing.T) {
	g := &walkGuardStore{Store: newTestStore(t), t: t}
	g.Store.CreateBucket("b")
	g.Store.SetBucketVersioning("b", "Enabled")
	g.Store.PutLifecycleRule("b", metadata.LifecycleRule{Status: "Enabled", NoncurrentVersionExpirationDays: 1})
	g.Store.PutObjectVersion(metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: "v1", ETag: "1", LastModified: old})
	latest := metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: "v2", ETag: "2", LastModified: old + 1, IsLatest: true}
	g.Store.PutObjectVersion(latest)
	g.Store.PutObjectMeta(latest)

	eng := &dataEngine{}
	w := NewWorker(&noLeaderStore{g}, eng, 3600, 0)
	w.scan()
	if len(eng.versions) != 0 {
		t.Fatalf("version data removed although its record stays: %v", eng.versions)
	}
	if _, err := g.Store.GetObjectVersion("b", "k", "v1"); err != nil {
		t.Fatal("the version record went although the store refused the delete")
	}
}

// The same for an expired object of a bucket without versioning.
func TestExpiryKeepsDataWhenRecordDeleteFails(t *testing.T) {
	g := &walkGuardStore{Store: newTestStore(t), t: t}
	g.Store.CreateBucket("b")
	g.Store.PutLifecycleRule("b", metadata.LifecycleRule{Status: "Enabled", ExpirationDays: 1})
	g.Store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", ETag: "e", LastModified: old})

	eng := &dataEngine{}
	w := NewWorker(&noLeaderStore{g}, eng, 3600, 0)
	w.scan()
	if len(eng.deleted) != 0 {
		t.Fatalf("object data removed although its record stays: %v", eng.deleted)
	}
}

// And for the null version of a bucket with versioning suspended, whose data
// goes with it.
func TestSuspendedExpiryKeepsDataWhenRecordDeleteFails(t *testing.T) {
	g := &walkGuardStore{Store: newTestStore(t), t: t}
	g.Store.CreateBucket("b")
	g.Store.SetBucketVersioning("b", "Suspended")
	g.Store.PutLifecycleRule("b", metadata.LifecycleRule{Status: "Enabled", ExpirationDays: 1})
	nv := metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: "null", ETag: "e", LastModified: old, IsLatest: true}
	g.Store.PutObjectVersion(nv)
	g.Store.PutObjectMeta(nv)

	eng := &dataEngine{}
	w := NewWorker(&noLeaderStore{g}, eng, 3600, 0)
	w.scan()
	if len(eng.deleted) != 0 || len(eng.versions) != 0 {
		t.Fatalf("null version data removed although its record stays: %v %v", eng.deleted, eng.versions)
	}
}

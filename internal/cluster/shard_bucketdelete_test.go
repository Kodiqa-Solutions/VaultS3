package cluster

import (
	"fmt"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// bucketsInShard finds n bucket names that hash to the wanted shard.
func bucketsInShard(t *testing.T, shard, shards, n int) []string {
	t.Helper()
	var out []string
	for i := 0; i < 10000 && len(out) < n; i++ {
		name := fmt.Sprintf("race-%d", i)
		if ShardForBucket(name, shards) == shard {
			out = append(out, name)
		}
	}
	if len(out) < n {
		t.Fatalf("found only %d bucket names in shard %d", len(out), shard)
	}
	return out
}

// With sharded metadata a bucket delete clears the bucket's shard (refused when
// a record is there) and then removes the bucket in the control group. A PUT
// through another node whose record reached the shard between the two was
// answered 200, and its object was lost with the bucket, or turned up in a
// bucket created later under the same name: about 6 rounds in 90 of a 3-node
// race test. The shard now flags such a record, and the sharded store asks the
// control group how the delete ended before it answers.
func TestShardedWriteRacingABucketDeleteIsNotAcknowledged(t *testing.T) {
	old := metadata.BucketDeleteSettleTimeout
	metadata.BucketDeleteSettleTimeout = 2 * time.Second
	t.Cleanup(func() { metadata.BucketDeleteSettleTimeout = old })

	m, err := BuildShardMap(2, 2, ringOf("node-0", "node-1", "node-2"), 1)
	if err != nil {
		t.Fatal(err)
	}
	nodes := newRoutedCluster(t, 3, m)
	shardLeader(t, nodesOf(nodes), 0)
	names := bucketsInShard(t, 0, m.Shards, 5)
	w := nodes[0]

	recordIn := func(bucket, key string) bool {
		got, _ := w.store.GetObjectMetaConsistent(bucket, key)
		return got != nil
	}
	// The delete's two steps, as BucketHandler.DeleteBucket takes them.
	clearShard := func(bucket string) {
		t.Helper()
		if err := w.store.DeleteBucketObjectMeta(bucket); err != nil {
			t.Fatalf("clear the shard of %s: %v", bucket, err)
		}
	}
	for _, b := range names {
		if err := w.control.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("bucket already gone", func(t *testing.T) {
		b := names[0]
		clearShard(b)
		if err := w.control.DeleteBucket(b); err != nil {
			t.Fatal(err)
		}
		err := w.store.PutObjectMeta(metadata.ObjectMeta{Bucket: b, Key: "k", Size: 1, ETag: "e"})
		if !metadata.IsNoSuchBucket(err) {
			t.Fatalf("a record committed after the bucket was deleted was answered %v", err)
		}
		if recordIn(b, "k") {
			t.Error("the record of the refused write was left in the shard")
		}
	})

	t.Run("delete ends while the write waits", func(t *testing.T) {
		b := names[1]
		clearShard(b)
		go func() {
			time.Sleep(200 * time.Millisecond)
			w.control.DeleteBucket(b)
		}()
		start := time.Now()
		err := w.store.PutObjectMeta(metadata.ObjectMeta{Bucket: b, Key: "k", Size: 1, ETag: "e"})
		if !metadata.IsNoSuchBucket(err) {
			t.Fatalf("a record committed between the delete's two steps was answered %v", err)
		}
		if time.Since(start) < 150*time.Millisecond {
			t.Error("the write did not wait for the delete to end")
		}
		if recordIn(b, "k") {
			t.Error("the record of the refused write was left in the shard")
		}
	})

	t.Run("versions too", func(t *testing.T) {
		b := names[2]
		clearShard(b)
		if err := w.control.DeleteBucket(b); err != nil {
			t.Fatal(err)
		}
		v := metadata.ObjectMeta{Bucket: b, Key: "k", VersionID: "v1", IsLatest: true, Size: 1, ETag: "e"}
		if err := w.store.PutObjectVersion(v); !metadata.IsNoSuchBucket(err) {
			t.Fatalf("a version committed after the bucket was deleted was answered %v", err)
		}
		if got, _ := w.store.GetObjectVersionConsistent(b, "k", "v1"); got != nil {
			t.Error("the version of the refused write was left in the shard")
		}
	})

	t.Run("bucket created again", func(t *testing.T) {
		b := names[3]
		clearShard(b)
		if err := w.control.DeleteBucket(b); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		if err := w.control.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := w.store.PutObjectMeta(metadata.ObjectMeta{Bucket: b, Key: "k", Size: 1, ETag: "e"}); err != nil {
			t.Fatalf("a write into the bucket created again: %v", err)
		}
		if time.Since(start) > time.Second {
			t.Error("a write into the bucket created again waited for a delete that had ended")
		}
		if !recordIn(b, "k") {
			t.Error("the record of a write into the bucket created again is gone")
		}
	})

	t.Run("delete that did not go through", func(t *testing.T) {
		b := names[4]
		clearShard(b)
		if err := w.store.PutObjectMeta(metadata.ObjectMeta{Bucket: b, Key: "k", Size: 1, ETag: "e"}); err != nil {
			t.Fatalf("a write into a bucket whose delete never removed it: %v", err)
		}
		if !recordIn(b, "k") {
			t.Error("the record of a write into a surviving bucket is gone")
		}
	})
}

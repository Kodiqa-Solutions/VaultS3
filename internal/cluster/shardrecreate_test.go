package cluster

import (
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// A bucket deleted and created again at once (terraform destroy, then apply)
// takes writes at once. The shard flags a record committed shortly after the
// delete's emptiness check, and the writer settles that with the control
// group. From a node that holds no copy of the shard the flag used to be lost:
// the write was tried on the next member, whose answer replaced it, and the
// client got 503 on every retry until the flag expired a minute later.
func TestWriteIntoRecreatedBucketFromOutsideTheShard(t *testing.T) {
	m, err := BuildShardMap(2, 2, ringOf("node-0", "node-1", "node-2"), 1)
	if err != nil {
		t.Fatal(err)
	}
	nodes := newRoutedCluster(t, 3, m)
	shardLeader(t, nodesOf(nodes), 0)
	shardLeader(t, nodesOf(nodes), 1)

	bucket := bucketInShard(t, 0, m.Shards)
	writer := nonMember(t, nodes, m, 0)

	if err := writer.control.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	if err := writer.store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: "old", Size: 1}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := writer.store.DeleteObjectMeta(bucket, "old"); err != nil {
		t.Fatal(err)
	}
	if err := writer.store.DeleteBucketObjectMeta(bucket); err != nil {
		t.Fatalf("delete check: %v", err)
	}
	if err := writer.control.DeleteBucket(bucket); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := writer.control.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := writer.store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: "new", Size: 2}); err != nil {
		t.Fatalf("write into the recreated bucket: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("write into the recreated bucket took %v", d)
	}
	// A read may be served by a shard follower that has not applied it yet.
	eventually(t, 10*time.Second, "the record is kept", func() bool {
		got, err := writer.store.GetObjectMeta(bucket, "new")
		return err == nil && got != nil && got.Size == 2
	})
}

// Whether a flagged write went into the bucket the delete checked or into one
// created again since used to be judged by comparing the bucket's creation
// time, set by the clock of the node that created it, with the shard leader's
// log time of the check. With clocks apart a recreated bucket looked older
// than the check (the write waited out the settle timeout), and a bucket whose
// creator ran ahead looked recreated while its delete was still going on (the
// write was acknowledged and then lost with the bucket). The check now names
// the bucket it checked.
func TestRecreatedBucketIsJudgedWithoutClocks(t *testing.T) {
	m, err := BuildShardMap(2, 2, ringOf("node-0", "node-1", "node-2"), 1)
	if err != nil {
		t.Fatal(err)
	}
	nodes := newRoutedCluster(t, 3, m)
	shardLeader(t, nodesOf(nodes), 0)
	shardLeader(t, nodesOf(nodes), 1)
	writer := nonMember(t, nodes, m, 0)
	buckets := bucketsInShard(t, 0, m.Shards, 2)

	// Recreated by a node whose clock is an hour behind.
	behind := buckets[0]
	if err := writer.control.CreateBucketAt(behind, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := writer.store.DeleteBucketObjectMeta(behind); err != nil {
		t.Fatalf("delete check: %v", err)
	}
	if err := writer.control.DeleteBucket(behind); err != nil {
		t.Fatal(err)
	}
	if err := writer.control.CreateBucketAt(behind, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := writer.store.PutObjectMeta(metadata.ObjectMeta{Bucket: behind, Key: "k", Size: 1}); err != nil {
		t.Fatalf("write into a bucket recreated by a slow clock: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("write into a bucket recreated by a slow clock took %v", d)
	}

	// Created by a node whose clock is an hour ahead, and its delete is
	// still going on when the write commits: the write must not be kept.
	ahead := buckets[1]
	if err := writer.control.CreateBucketAt(ahead, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := writer.store.DeleteBucketObjectMeta(ahead); err != nil {
		t.Fatalf("delete check: %v", err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		writer.control.DeleteBucket(ahead)
	}()
	err = writer.store.PutObjectMeta(metadata.ObjectMeta{Bucket: ahead, Key: "k", Size: 1})
	if !metadata.IsNoSuchBucket(err) {
		t.Fatalf("write during the delete of a bucket made by a fast clock: %v, want no such bucket", err)
	}
}

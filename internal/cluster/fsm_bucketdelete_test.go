package cluster

import (
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/hashicorp/raft"
)

// The node handling a bucket delete checks that the bucket is empty and then
// proposes the delete's commands. A PUT through another node can commit in
// between. The state machine refuses the delete then, on every node alike, so
// the object is neither wiped nor left under a bucket that no longer exists.
func TestFSMRefusesToDeleteABucketWrittenToAfterTheCheck(t *testing.T) {
	fsm, store := newBatchTestFSM(t)
	fsm.Apply(cmdLog(t, 1, CmdPutObjectMeta, meta("k", 3)))
	resp := fsm.Apply(cmdLog(t, 2, CmdDeleteBucketObjectMeta, struct{ Bucket string }{"b"}))
	if err, _ := resp.(error); !metadata.IsBucketNotEmpty(err) {
		t.Errorf("clearing the object records of a bucket holding an object: %v", resp)
	}
	resp = fsm.Apply(cmdLog(t, 3, CmdDeleteBucket, struct{ Name string }{"b"}))
	if err, _ := resp.(error); !metadata.IsBucketNotEmpty(err) {
		t.Errorf("deleting a bucket holding an object: %v", resp)
	}
	if m, err := store.GetObjectMeta("b", "k"); err != nil || m == nil {
		t.Errorf("the object's record is gone: %v", err)
	}
	if !store.BucketExists("b") {
		t.Error("the bucket is gone")
	}
	if err, _ := resp.(error); err != nil && !isSemanticApplyError(err) {
		t.Error("a refused delete is logged as a failed apply on every node")
	}

	// An empty bucket is deleted as before, delete markers and all.
	fsm.Apply(cmdLog(t, 4, CmdDeleteObjectMeta, struct{ Bucket, Key string }{"b", "k"}))
	fsm.Apply(cmdLog(t, 5, CmdPutObjectMeta, metadata.ObjectMeta{Bucket: "b", Key: "gone", DeleteMarker: true}))
	if resp := fsm.Apply(cmdLog(t, 6, CmdDeleteBucketObjectMeta, struct{ Bucket string }{"b"})); resp != nil {
		t.Errorf("clearing an empty bucket: %v", resp)
	}
	if resp := fsm.Apply(cmdLog(t, 7, CmdDeleteBucket, struct{ Name string }{"b"})); resp != nil {
		t.Errorf("deleting an empty bucket: %v", resp)
	}
}

// A write that committed after a bucket was deleted left its record behind.
// Creating a bucket of that name through the state machine must drop it on
// every node, as Store.CreateBucket does on a single node, so the new bucket
// does not serve the old object as its own.
func TestFSMCreateBucketDropsLeftoverRecords(t *testing.T) {
	fsm, store := newBatchTestFSM(t)
	// Written straight to the store: the state machine now refuses it (see
	// TestFSMRefusesARecordForABucketThatIsGone), but a node that ran an
	// earlier version may hold one.
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "x", Key: "k", Size: 3, ETag: "e"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := store.GetObjectMeta("x", "k"); m == nil {
		t.Fatal("test setup: the leftover record was not written")
	}
	if resp := fsm.Apply(cmdLog(t, 2, CmdCreateBucket, struct{ Name string }{"x"})); resp != nil {
		t.Fatalf("create: %v", resp)
	}
	if m, _ := store.GetObjectMeta("x", "k"); m != nil {
		t.Errorf("the new bucket serves a record left from the deleted one: %+v", m)
	}
	if objs, _, _ := store.ListLatestObjects("x", "", "", 10); len(objs) != 0 {
		t.Errorf("the new bucket lists %d objects", len(objs))
	}
}

// A PUT through another node checks that the bucket exists and then commits its
// record; the bucket delete can commit in between. The record used to be
// applied, the PUT answered 200, and the object was lost with the bucket (or
// showed up in a bucket created later under the same name). The state machine
// now refuses it, one entry at a time and inside a batch alike, so the PUT
// fails instead. A bucket created earlier in the same batch counts.
func TestFSMRefusesARecordForABucketThatIsGone(t *testing.T) {
	fsm, store := newBatchTestFSM(t)
	if resp := fsm.Apply(cmdLog(t, 1, CmdDeleteBucketObjectMeta, struct{ Bucket string }{"b"})); resp != nil {
		t.Fatalf("clear: %v", resp)
	}
	if resp := fsm.Apply(cmdLog(t, 2, CmdDeleteBucket, struct{ Name string }{"b"})); resp != nil {
		t.Fatalf("delete: %v", resp)
	}

	resp := fsm.Apply(cmdLog(t, 3, CmdPutObjectMeta, meta("late", 3)))
	if err, _ := resp.(error); !metadata.IsNoSuchBucket(err) {
		t.Errorf("a record for a deleted bucket was answered %v", resp)
	}
	if err, _ := resp.(error); err != nil && !isSemanticApplyError(err) {
		t.Error("a refused record is logged as a failed apply on every node")
	}
	resp = fsm.Apply(cmdLog(t, 4, CmdPutObjectVersion, metadata.ObjectMeta{Bucket: "b", Key: "late", VersionID: "v1", Size: 3, ETag: "e", IsLatest: true}))
	if err, _ := resp.(error); !metadata.IsNoSuchBucket(err) {
		t.Errorf("a version for a deleted bucket was answered %v", resp)
	}

	resps := fsm.ApplyBatch([]*raft.Log{
		cmdLog(t, 5, CmdPutObjectMeta, meta("batched", 1)),
		cmdLog(t, 6, CmdCreateBucket, struct{ Name string }{"new"}),
		cmdLog(t, 7, CmdPutObjectMeta, metadata.ObjectMeta{Bucket: "new", Key: "k", Size: 1, ETag: "e"}),
		cmdLog(t, 8, CmdPutObjectMeta, meta("batched2", 1)),
		cmdLog(t, 9, CmdPutObjectMeta, metadata.ObjectMeta{Bucket: "new", Key: "k2", Size: 1, ETag: "e"}),
	})
	for _, i := range []int{0, 3} {
		if err, _ := resps[i].(error); !metadata.IsNoSuchBucket(err) {
			t.Errorf("batched record %d for a deleted bucket was answered %v", i, resps[i])
		}
	}
	for _, i := range []int{1, 2, 4} {
		if resps[i] != nil {
			t.Errorf("batch entry %d: %v", i, resps[i])
		}
	}

	for _, k := range []string{"late", "batched", "batched2"} {
		if m, _ := store.GetObjectMeta("b", k); m != nil {
			t.Errorf("a record for the deleted bucket was stored: %+v", m)
		}
	}
	if vs, _, _ := store.ListObjectVersions("b", "", "", "", 10); len(vs) != 0 {
		t.Errorf("a version for the deleted bucket was stored: %+v", vs)
	}
	for _, k := range []string{"k", "k2"} {
		if m, _ := store.GetObjectMeta("new", k); m == nil {
			t.Errorf("the record of %s in the bucket created in the same batch is missing", k)
		}
	}
}

// A shard holds no buckets, so it cannot refuse. It notes when a bucket delete
// found the bucket empty and answers a record committed after that, within the
// window, with ErrBucketDeleteInFlight, the record kept. Decided from the log
// times, so every member answers alike; a record before the check, or long
// after it, is answered as before.
func TestShardFSMFlagsARecordAfterABucketDeleteCheck(t *testing.T) {
	store, err := metadata.NewStore(t.TempDir() + "/shard.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fsm := NewShardFSM(store)
	at := func(l *raft.Log, ts time.Time) *raft.Log { l.AppendedAt = ts; return l }
	t0 := time.Unix(1_800_000_000, 0)

	if resp := fsm.Apply(at(cmdLog(t, 1, CmdPutObjectMeta, meta("before", 1)), t0)); resp != nil {
		t.Fatalf("a record before any delete check: %v", resp)
	}
	fsm.Apply(at(cmdLog(t, 2, CmdDeleteObjectMeta, struct{ Bucket, Key string }{"b", "before"}), t0))
	if resp := fsm.Apply(at(cmdLog(t, 3, CmdDeleteBucketObjectMeta, struct{ Bucket string }{"b"}), t0.Add(time.Second))); resp != nil {
		t.Fatalf("clear an empty bucket: %v", resp)
	}

	resp := fsm.Apply(at(cmdLog(t, 4, CmdPutObjectMeta, meta("after", 1)), t0.Add(2*time.Second)))
	since, ok := metadata.BucketDeleteInFlightSince(asErr(resp))
	if !ok || since != t0.Add(time.Second).UnixNano() {
		t.Errorf("a record right after the check was answered %v (since %d, flagged %v)", resp, since, ok)
	}
	if m, _ := store.GetObjectMeta("b", "after"); m == nil {
		t.Error("the flagged record was not kept")
	}
	resps := fsm.ApplyBatch([]*raft.Log{at(cmdLog(t, 5, CmdPutObjectMeta, meta("batched", 1)), t0.Add(3*time.Second))})
	if _, ok := metadata.BucketDeleteInFlightSince(asErr(resps[0])); !ok {
		t.Errorf("a batched record right after the check was answered %v", resps[0])
	}
	resp = fsm.Apply(at(cmdLog(t, 6, CmdPutObjectVersion, metadata.ObjectMeta{Bucket: "b", Key: "v", VersionID: "v1", IsLatest: true}), t0.Add(4*time.Second)))
	if _, ok := metadata.BucketDeleteInFlightSince(asErr(resp)); !ok {
		t.Errorf("a version right after the check was answered %v", resp)
	}
	if err := asErr(resp); err != nil && !isSemanticApplyError(err) {
		t.Error("a flagged record is logged as a failed apply on every node")
	}

	late := t0.Add(time.Second + metadata.BucketDeleteRaceWindow + time.Second)
	if resp := fsm.Apply(at(cmdLog(t, 7, CmdPutObjectMeta, meta("late", 1)), late)); resp != nil {
		t.Errorf("a record long after the check was answered %v", resp)
	}
	if resp := fsm.Apply(at(cmdLog(t, 8, CmdPutObjectMeta, metadata.ObjectMeta{Bucket: "other", Key: "k"}), t0.Add(2*time.Second))); resp != nil {
		t.Errorf("a record of another bucket was answered %v", resp)
	}
}

func asErr(v interface{}) error { e, _ := v.(error); return e }

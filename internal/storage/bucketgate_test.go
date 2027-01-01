package storage

import (
	"testing"
	"time"
)

// A bucket delete waits for a write committing in the bucket, and a write
// arriving while the delete runs waits for it to end.
func TestBucketDeleteGateExcludesCommits(t *testing.T) {
	unlockKey := LockCommit("gb", "k")
	if _, ok := LockBucketDelete("gb", 30*time.Millisecond); ok {
		t.Fatal("a bucket delete went ahead while a write was committing in the bucket")
	}
	// Other buckets are not held up.
	other, ok := LockBucketDelete("other", time.Second)
	if !ok {
		t.Fatal("a write in one bucket held up the delete of another")
	}
	other()

	// The same holder may take a second key of the bucket.
	LockCommit("gb", "k2")()

	got := make(chan func(), 1)
	go func() {
		u, ok := LockBucketDelete("gb", 5*time.Second)
		if !ok {
			t.Error("the delete gave up although the write ended")
			u = func() {}
		}
		got <- u
	}()
	time.Sleep(20 * time.Millisecond)
	unlockKey()
	unlockDelete := <-got

	entered := make(chan struct{})
	go func() { LockCommit("gb", "k")(); close(entered) }()
	select {
	case <-entered:
		t.Fatal("a write committed in a bucket being deleted")
	case <-time.After(30 * time.Millisecond):
	}
	// Reads do not pass the gate: a GET never waits for a bucket delete.
	LockCommitRead("gb", "k")()
	unlockDelete()
	unlockDelete() // harmless
	<-entered

	bucketGates.mu.Lock()
	defer bucketGates.mu.Unlock()
	if n := len(bucketGates.m); n != 0 {
		t.Errorf("%d bucket gates left in memory", n)
	}
}

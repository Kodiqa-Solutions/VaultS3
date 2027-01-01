package storage

import (
	"sync"
	"time"
)

// The bucket gate keeps a bucket delete on this node apart from the writes into
// that bucket. Every holder of a key's commit lock (LockCommit) is inside the
// gate, which is where an upload puts its data in place and records it, and a
// delete stops the bucket's gate before it checks that the bucket is empty.
//
// Without it a PUT could commit between that check and the delete's removal of
// the bucket's folder and records: both requests succeeded and the object was
// gone. Or it committed just after, and its file and record outlived the bucket,
// so a bucket created later under the same name held the old object.
//
// Writes never wait for each other here, so a holder may take the commit lock of
// a second key of the bucket. A delete only closes the gate once no write is
// inside, and while it is closed nobody inside can be waiting on it.

type bucketGate struct {
	writers  int
	deleting bool
	refs     int // writers, waiters and the delete that use this entry
}

var bucketGates struct {
	mu   sync.Mutex
	cond *sync.Cond
	m    map[string]*bucketGate
}

func init() {
	bucketGates.cond = sync.NewCond(&bucketGates.mu)
	bucketGates.m = map[string]*bucketGate{}
}

func gateFor(bucket string) *bucketGate {
	g := bucketGates.m[bucket]
	if g == nil {
		g = &bucketGate{}
		bucketGates.m[bucket] = g
	}
	g.refs++
	return g
}

func dropGate(bucket string, g *bucketGate) {
	if g.refs--; g.refs == 0 {
		delete(bucketGates.m, bucket)
	}
}

// enterBucket lets a write into the bucket, after a delete of it under way has
// ended, and returns how it leaves.
func enterBucket(bucket string) (leave func()) {
	bucketGates.mu.Lock()
	g := gateFor(bucket)
	for g.deleting {
		bucketGates.cond.Wait()
	}
	g.writers++
	bucketGates.mu.Unlock()
	return func() {
		bucketGates.mu.Lock()
		if g.writers--; g.writers == 0 {
			bucketGates.cond.Broadcast()
		}
		dropGate(bucket, g)
		bucketGates.mu.Unlock()
	}
}

// LockBucketDelete waits up to patience for the writes inside the bucket's gate
// to end, then keeps new ones out until the returned unlock. ok is false when
// writes were still going on at the end of patience: the bucket is in use, and
// the delete should be refused rather than wait on.
//
// The caller must hold no commit lock of the bucket.
func LockBucketDelete(bucket string, patience time.Duration) (unlock func(), ok bool) {
	bucketGates.mu.Lock()
	defer bucketGates.mu.Unlock()
	g := gateFor(bucket)
	expired := false
	timer := time.AfterFunc(patience, func() {
		bucketGates.mu.Lock()
		expired = true
		bucketGates.cond.Broadcast()
		bucketGates.mu.Unlock()
	})
	defer timer.Stop()
	// Another delete of the bucket closes the gate as well: one at a time.
	for (g.writers > 0 || g.deleting) && !expired {
		bucketGates.cond.Wait()
	}
	if g.writers > 0 || g.deleting {
		dropGate(bucket, g)
		return nil, false
	}
	g.deleting = true
	var once sync.Once
	return func() {
		once.Do(func() {
			bucketGates.mu.Lock()
			g.deleting = false
			bucketGates.cond.Broadcast()
			dropGate(bucket, g)
			bucketGates.mu.Unlock()
		})
	}, true
}

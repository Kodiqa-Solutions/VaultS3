package storage

import "sync"

// LockCommit serializes the changes of one key's record on this node: the last
// step of an upload, a delete, and a change of its lock or tags. Each of them
// reads the record, decides, and writes it back or replaces the data under it.
// Interleaved, a tag change put the previous object's record over new data, a
// legal hold set while an upload ended was lost, and a delete left a record with
// no data behind it.
//
// An upload takes it when its last byte has arrived (BodyCheck, BodyLock), never
// while a client is still sending. A holder of the key's shared or exclusive
// lock (LockObjectKey) may take this one, and not the other way round.
func LockCommit(bucket, key string) (unlock func()) {
	return lockCommit(bucket, key, false)
}

// LockCommitRead is the reader's side of LockCommit. A reader holding it sees
// no change of the key's record or data: a write replaces the data and writes
// its record under LockCommit, so the two never disagree for a reader that
// checks under this lock. Readers do not wait for each other.
//
// It takes no other lock, and a caller must hold none of the key's locks when
// taking it: a reader checks under it after it has opened the data.
func LockCommitRead(bucket, key string) (unlock func()) {
	return lockCommit(bucket, key, true)
}

func lockCommit(bucket, key string, read bool) (unlock func()) {
	leave := func() {}
	if !read {
		leave = enterBucket(bucket)
	}
	id := bucket + "\x00" + key
	commitLocks.mu.Lock()
	if commitLocks.m == nil {
		commitLocks.m = map[string]*commitLock{}
	}
	l := commitLocks.m[id]
	if l == nil {
		l = &commitLock{}
		commitLocks.m[id] = l
	}
	l.refs++
	commitLocks.mu.Unlock()
	if read {
		l.mu.RLock()
	} else {
		l.mu.Lock()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if read {
				l.mu.RUnlock()
			} else {
				l.mu.Unlock()
			}
			commitLocks.mu.Lock()
			if l.refs--; l.refs == 0 {
				delete(commitLocks.m, id)
			}
			commitLocks.mu.Unlock()
			leave()
		})
	}
}

type commitLock struct {
	mu   sync.RWMutex
	refs int
}

var commitLocks struct {
	mu sync.Mutex
	m  map[string]*commitLock
}

// CommitHold is a commit lock taken at some point of a write, possibly by a
// goroutine of the engine that reads the body, and given back at its end. The
// zero value is ready to use.
type CommitHold struct {
	mu       sync.Mutex
	unlock   func()
	released bool
}

// Take takes the lock once. After Release it does nothing.
func (c *CommitHold) Take(bucket, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unlock == nil && !c.released {
		c.unlock = LockCommit(bucket, key)
	}
}

// Release gives the lock back, if it was taken.
func (c *CommitHold) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released = true
	if c.unlock != nil {
		c.unlock()
		c.unlock = nil
	}
}

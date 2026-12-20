package storage

import (
	"io"
	"strings"
	"sync"
)

// Per-key locks between client writes of an object's plain (unversioned)
// data on this node and replica copies of it arriving from other nodes.
//
// A client write holds the key shared from the engine write to the metadata
// commit; a replica copy holds it exclusively from checking the metadata to
// its own write. Without it, a copy of the previous object that was checked
// before a client overwrite could land after it and replace the new bytes.
// Client writes never wait for each other: a client may start a second
// upload of a key while the first is still sending (S3 allows it, and the
// conformance suite does it), and a lock held across the first body would
// never be released.

// LockObjectKeyShared is the lock a client write takes. It returns the
// unlock.
func LockObjectKeyShared(bucket, key string) func() {
	l, release := keyLockFor(bucket, key)
	l.mu.Lock()
	for l.copying {
		l.cond.Wait()
	}
	l.writers++
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		if l.writers--; l.writers == 0 {
			l.cond.Broadcast()
		}
		l.mu.Unlock()
		release()
	}
}

// LockObjectKey is the lock a replica copy takes. It returns the unlock.
func LockObjectKey(bucket, key string) func() {
	l, release := keyLockFor(bucket, key)
	l.mu.Lock()
	for l.copying || l.writers > 0 {
		l.cond.Wait()
	}
	l.copying = true
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		l.copying = false
		l.cond.Broadcast()
		l.mu.Unlock()
		release()
	}
}

// TryLockObjectKey is LockObjectKey for a caller that cannot wait for a client
// write under way, which may last as long as its upload.
func TryLockObjectKey(bucket, key string) (unlock func(), ok bool) {
	l, release := keyLockFor(bucket, key)
	l.mu.Lock()
	if l.copying || l.writers > 0 {
		l.mu.Unlock()
		release()
		return nil, false
	}
	l.copying = true
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		l.copying = false
		l.cond.Broadcast()
		l.mu.Unlock()
		release()
	}, true
}

func keyLockFor(bucket, key string) (*keyLock, func()) {
	id := bucket + "\x00" + key
	keyLocks.mu.Lock()
	if keyLocks.m == nil {
		keyLocks.m = map[string]*keyLock{}
	}
	l := keyLocks.m[id]
	if l == nil {
		l = &keyLock{}
		l.cond = sync.NewCond(&l.mu)
		keyLocks.m[id] = l
	}
	l.refs++
	keyLocks.mu.Unlock()
	return l, func() {
		keyLocks.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(keyLocks.m, id)
		}
		keyLocks.mu.Unlock()
	}
}

// keyLock lets any number of client writes in at once, or one copy. A
// waiting copy does not hold new client writes back (sync.RWMutex would):
// a client sending two uploads of a key, the second before the first ends,
// would then wait for itself.
type keyLock struct {
	mu      sync.Mutex
	cond    *sync.Cond
	writers int
	copying bool
	refs    int // guarded by keyLocks.mu
}

var keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

// VersionLockKey is the key a version's copy is locked under, apart from the
// plain object and from other versions of the key.
func VersionLockKey(key, version string) string {
	if version == "" {
		return key
	}
	return key + "\x00" + version
}

// BodyLock reads an object's body from another server and takes the key's
// shared lock, and its commit lock (LockCommit), when the last byte has arrived, before the engine puts the object
// in place. Held while reading, it would make replica copies of the key, and
// replica repair with them, wait for a source that has stopped sending.
type BodyLock struct {
	bucket, key string
	body        io.Reader
	left        int64 // bytes still expected, negative if unknown

	// Check, if set, runs once the lock is held and before the engine sees the
	// end of the body: its error fails the write before anything is replaced.
	Check func() error

	mu       sync.Mutex
	unlock   func()
	released bool
	err      error // from Check
}

// NewBodyLock wraps a body of size bytes (negative if unknown). The caller
// calls Hold once the object is stored and Release once its record is.
func NewBodyLock(bucket, key string, body io.Reader, size int64) *BodyLock {
	return &BodyLock{bucket: bucket, key: key, body: body, left: size}
}

func (b *BodyLock) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	ended := err == io.EOF
	if b.left >= 0 {
		// An engine told the size may stop reading there and never see the end.
		if b.left -= int64(n); b.left <= 0 {
			b.left, ended = 0, true
		}
	}
	if ended {
		if cerr := b.Hold(); cerr != nil {
			return 0, cerr // not n: a full read would hide the error
		}
	}
	return n, err
}

// Hold takes the lock if reading has not, and returns Check's error.
func (b *BodyLock) Hold() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unlock == nil && !b.released {
		shared := LockObjectKeyShared(b.bucket, b.key)
		key, _, _ := strings.Cut(b.key, "\x00") // without a version (VersionLockKey)
		commit := LockCommit(b.bucket, key)
		b.unlock = func() { commit(); shared() }
		if b.Check != nil {
			b.err = b.Check()
		}
	}
	return b.err
}

// Release gives the lock back, and keeps a read still going on from taking it.
func (b *BodyLock) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = true
	if b.unlock != nil {
		b.unlock()
		b.unlock = nil
	}
}

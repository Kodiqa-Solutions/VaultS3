package s3

import (
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

type barrierStore struct {
	*metadata.Store
	barriers int
}

func (b *barrierStore) ReadBarrier() error { b.barriers++; return nil }

// On a follower a lock decision read a lagging local copy, so a COMPLIANCE
// retention set a moment earlier could be downgraded. The lock check catches up
// first, on every bucket: a lock can be set on an object of any.
func TestLockDecisionsCatchUpWithTheCluster(t *testing.T) {
	s, err := metadata.NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	bs := &barrierStore{Store: s}
	h := &ObjectHandler{store: bs}
	for i, b := range []string{"locked", "plain"} {
		if err := s.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
		if err := s.SetBucketObjectLockEnabled(b, b == "locked"); err != nil {
			t.Fatal(err)
		}
		if err := h.checkObjectLock(b, "k", ""); err != nil {
			t.Fatal(err)
		}
		if bs.barriers != i+1 {
			t.Errorf("%s: %d barriers before the lock decision, want %d", b, bs.barriers, i+1)
		}
	}
}

type laggingBarrierStore struct {
	*metadata.Store
	behind func()
}

func (l *laggingBarrierStore) ReadBarrier() error {
	if l.behind != nil {
		l.behind()
		l.behind = nil
	}
	return nil
}

// A legal hold set through another node on a bucket without object lock, not
// yet applied on this one, still stops a delete or overwrite that lands here.
func TestAHoldNotYetAppliedHereStopsADeleteOnABucketWithoutObjectLock(t *testing.T) {
	s, err := metadata.NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.CreateBucket("plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObjectMeta(metadata.ObjectMeta{Bucket: "plain", Key: "k", Size: 1}); err != nil {
		t.Fatal(err)
	}
	lag := &laggingBarrierStore{Store: s, behind: func() {
		m, err := s.GetObjectMeta("plain", "k")
		if err != nil {
			t.Fatal(err)
		}
		m.LegalHold = true
		if err := s.PutObjectMeta(*m); err != nil {
			t.Fatal(err)
		}
	}}
	h := &ObjectHandler{store: lag}
	if _, err := h.deleteCurrentObject("plain", "k", false); err == nil {
		t.Fatal("deleted an object under a hold set on another node")
	}
	if err := h.checkReplaceLock("plain", "k", "", false); err == nil {
		t.Fatal("would replace an object under a hold set on another node")
	}
}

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

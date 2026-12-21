package metadata

import (
	"errors"
	"path/filepath"
	"testing"
)

type behindStore struct {
	*Store
	behind   func()
	fail     error
	barriers int
}

func (b *behindStore) ReadBarrier() error {
	b.barriers++
	if b.fail != nil {
		return b.fail
	}
	if b.behind != nil {
		b.behind()
		b.behind = nil
	}
	return nil
}

// A node that was behind answered "empty" for a bucket holding an object just
// written through another node, and the bucket delete that followed dropped
// that object's record on every node.
func TestBucketHasDataCatchesUpFirst(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	lag := &behindStore{Store: s, behind: func() {
		if err := s.PutObjectMeta(ObjectMeta{Bucket: "b", Key: "k", Size: 1, LegalHold: true}); err != nil {
			t.Fatal(err)
		}
	}}
	has, err := BucketHasData(lag, "b")
	if err != nil {
		t.Fatal(err)
	}
	if !has {
		t.Error("a bucket holding an object written on another node was reported empty")
	}
	// A node that cannot catch up cannot tell: the caller refuses.
	cut := &behindStore{Store: s, fail: errors.New("no leader")}
	if _, err := BucketHasData(cut, "b"); err == nil {
		t.Error("no error from a node that could not catch up")
	}
}

package metadata

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// lockLagRaft is a follower that has not applied the leader's last write yet: a
// default retention set through another node. ReadBarrier catches it up.
type lockLagRaft struct {
	followerRaft
	catchUp func() error
}

func (l *lockLagRaft) ReadBarrier(d time.Duration) error {
	_ = l.followerRaft.ReadBarrier(d)
	if l.catchUp != nil {
		return l.catchUp()
	}
	return nil
}

// A PUT on a node behind the leader read the bucket's default retention from its
// own copy, which did not have the COMPLIANCE default set a moment earlier
// through another node, and recorded an object anyone could delete at once.
func TestDefaultRetentionIsReadCaughtUp(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, b := range []string{"locked", "plain"} {
		if err := s.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetBucketVersioning("locked", "Enabled"); err != nil {
		t.Fatal(err)
	}
	r := &lockLagRaft{catchUp: func() error { return s.SetBucketDefaultRetention("locked", "COMPLIANCE", 1) }}
	d := NewDistributedStore(s, r)

	m := ObjectMeta{Bucket: "locked", Key: "k"}
	if err := ApplyDefaultRetention(d, &m); err != nil {
		t.Fatal(err)
	}
	if m.RetentionMode != "COMPLIANCE" || !Locked(&m) {
		t.Fatalf("object recorded with retention %q, want the COMPLIANCE default the leader has", m.RetentionMode)
	}

	// A bucket without versioning cannot have object lock, and its PUTs do not
	// wait for the leader.
	r.barriers = 0
	if err := ApplyDefaultRetention(d, &ObjectMeta{Bucket: "plain", Key: "k"}); err != nil || r.barriers != 0 {
		t.Fatalf("unversioned bucket: err=%v barriers=%d, want no wait", err, r.barriers)
	}

	// A node that cannot catch up cannot tell, and the object must not be
	// recorded without the lock it may need.
	cut := NewDistributedStore(s, &lockLagRaft{catchUp: func() error { return errors.New("no leader") }})
	if err := ApplyDefaultRetention(cut, &ObjectMeta{Bucket: "locked", Key: "k2"}); !errors.Is(err, ErrShardUnavailable) {
		t.Fatalf("err = %v, want ErrShardUnavailable", err)
	}
}

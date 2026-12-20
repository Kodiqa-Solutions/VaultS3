package metadata

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestDeleteVersionPromotesTheNewestLeft(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	id := func(sec int64) string { return fmt.Sprintf("%016xaaaa", sec*1e9) }
	put := func(key, version string, sec int64) {
		t.Helper()
		m := ObjectMeta{Bucket: "b", Key: key, VersionID: version, LastModified: sec, IsLatest: true}
		if err := s.PutObjectVersion(m); err != nil {
			t.Fatal(err)
		}
		if err := s.PutObjectMeta(m); err != nil {
			t.Fatal(err)
		}
	}
	current := func(key string) string {
		m, err := s.GetObjectMeta("b", key)
		if err != nil {
			return "gone"
		}
		return m.VersionID
	}
	// More versions than one page, and neighbours in the index.
	put("k", "null", 100)
	for i := int64(1); i <= 250; i++ {
		put("k", id(200+i), 200+i)
	}
	put("k2", id(9000), 9000)
	put("j", id(9000), 9000)
	for _, c := range [][2]string{{id(450), id(449)}, {id(300), id(449)}, {"null", id(449)}, {id(449), id(448)}} {
		if err := DeleteVersion(s, "b", "k", c[0]); err != nil {
			t.Fatal(err)
		}
		if got := current("k"); got != c[1] {
			t.Errorf("after deleting %s: current %s, want %s", c[0], got, c[1])
		}
	}
	// A null version written later, with versioning suspended, is the newer one.
	put("s", id(100), 100)
	put("s", "null", 200)
	put("s", id(300), 300)
	if err := DeleteVersion(s, "b", "s", id(300)); err != nil || current("s") != "null" {
		t.Errorf("current %s (%v), want null", current("s"), err)
	}
	if err := DeleteVersion(s, "b", "k2", id(9000)); err != nil || current("k2") != "gone" {
		t.Errorf("the last version: current %s (%v)", current("k2"), err)
	}
}

func TestApplyDefaultRetention(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	m := ObjectMeta{Bucket: "b"}
	if err := ApplyDefaultRetention(s, &m); err != nil || Locked(&m) {
		t.Errorf("no default: %+v %v", m, err)
	}
	if err := s.SetBucketDefaultRetention("b", "GOVERNANCE", 1); err != nil {
		t.Fatal(err)
	}
	if err := ApplyDefaultRetention(s, &m); err != nil || m.RetentionMode != "GOVERNANCE" || m.RetentionUntil <= time.Now().Unix() {
		t.Errorf("with a default: %+v %v", m, err)
	}
	own := ObjectMeta{Bucket: "b", RetentionMode: "COMPLIANCE", RetentionUntil: 5}
	if err := ApplyDefaultRetention(s, &own); err != nil || own.RetentionUntil != 5 {
		t.Errorf("an object's own retention was changed: %+v %v", own, err)
	}
}

package metadata

import (
	"fmt"
	"path/filepath"
	"testing"
)

// A prefix listing reads only the records under the prefix. It used to seek
// to the start of the bucket and decode every version record of it, so the
// cost of one request grew with the bucket, not with the result.
func TestListObjectVersionsPrefixReadsOnlyItsRange(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, k := range []string{"a/1", "a/2", "b/1", "b/2", "c/1", "c/2"} {
		for i := 0; i < 5; i++ {
			if err := s.PutObjectVersion(ObjectMeta{Bucket: "bk", Key: k, VersionID: fmt.Sprintf("v%d", i)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Another bucket whose name extends this one must not leak in.
	if err := s.PutObjectVersion(ObjectMeta{Bucket: "bk2", Key: "b/1", VersionID: "v0"}); err != nil {
		t.Fatal(err)
	}
	decoded := 0
	versionListDecodeHook = func() { decoded++ }
	defer func() { versionListDecodeHook = nil }()

	got, truncated, err := s.ListObjectVersions("bk", "b/", "", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 || truncated {
		t.Fatalf("got %d versions (truncated %v), want b/'s 10", len(got), truncated)
	}
	for _, m := range got {
		if m.Bucket != "bk" || (m.Key != "b/1" && m.Key != "b/2") {
			t.Fatalf("unexpected entry %s/%s/%s", m.Bucket, m.Key, m.VersionID)
		}
	}
	if decoded != 10 {
		t.Fatalf("decoded %d records for 10 matches, want only the prefix range", decoded)
	}

	// A key-marker before the prefix starts at the prefix, one inside it
	// continues from the marker, one past it returns nothing.
	got, _, _ = s.ListObjectVersions("bk", "b/", "a/2", "", 1000)
	if len(got) != 10 {
		t.Fatalf("marker before prefix: got %d, want 10", len(got))
	}
	got, _, _ = s.ListObjectVersions("bk", "b/", "b/1", "v2", 1000)
	if len(got) != 7 || got[0].Key != "b/1" || got[0].VersionID != "v3" {
		t.Fatalf("marker inside prefix: got %d starting %v", len(got), got)
	}
	got, _, _ = s.ListObjectVersions("bk", "b/", "c/1", "", 1000)
	if len(got) != 0 {
		t.Fatalf("marker past prefix: got %d, want 0", len(got))
	}
	// A prefix that matches nothing reads nothing.
	decoded = 0
	got, _, _ = s.ListObjectVersions("bk", "zzz", "", "", 1000)
	if len(got) != 0 || decoded != 0 {
		t.Fatalf("empty prefix range: got %d, decoded %d", len(got), decoded)
	}
}

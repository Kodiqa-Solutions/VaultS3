package s3

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// Regression (5.0.24 full review): a key with invalid UTF-8 was accepted, and
// its record, saved as JSON, said its key was "dir/\uFFFDx". Listings showed a
// key that does not exist and a delimited listing repeated "dir/". A new such
// key is refused now, as on AWS, by each way a write names one.
func TestANewKeyMustBeValidUTF8(t *testing.T) {
	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/utf8b", "").must(t, "bucket")
	for _, req := range []struct{ method, path string }{
		{http.MethodPut, "/utf8b/dir/%FFx"},
		{http.MethodPost, "/utf8b/dir/%FFx?uploads"},
	} {
		r := e.admin(t, req.method, req.path, "x")
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, "UTF-8") {
			t.Errorf("%s %s: %d %.200s", req.method, req.path, r.code, r.body)
		}
	}
	if m, err := e.store.GetObjectMeta("utf8b", "dir/\xffx"); err == nil && m != nil {
		t.Errorf("a record was stored for the invalid key: %+v", m)
	}
	if msg := newObjectKeyProblem("dir/\xffx"); msg == "" {
		t.Error("a form or Snowball key with invalid UTF-8 is accepted")
	}
	// Valid UTF-8 beyond ASCII is still a key.
	e.admin(t, http.MethodPut, "/utf8b/caf%C3%A9/%E6%97%A5", "x").must(t, "a UTF-8 key")
}

// An object an earlier version stored under such a key stays open to
// requests on its own key: its tags can change and it can be deleted.
func TestAStoredKeyWithInvalidUTF8StaysReachable(t *testing.T) {
	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/u8old", "").must(t, "bucket")
	key := "old\xff"
	if err := e.store.PutObjectMeta(metadata.ObjectMeta{Bucket: "u8old", Key: key, Size: 0, ETag: `"d41d8cd98f00b204e9800998ecf8427e"`}); err != nil {
		t.Fatal(err)
	}
	tagging := `<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>`
	if r := e.admin(t, http.MethodPut, "/u8old/old%FF?tagging", tagging); r.code != http.StatusOK {
		t.Errorf("tagging the stored object: %d %.200s", r.code, r.body)
	}
	if r := e.admin(t, http.MethodDelete, "/u8old/old%FF", ""); r.code != http.StatusNoContent {
		t.Errorf("deleting the stored object: %d %.200s", r.code, r.body)
	}
	if m, err := e.store.GetObjectMeta("u8old", key); err == nil && m != nil {
		t.Error("the stored object is still there after its delete")
	}
}

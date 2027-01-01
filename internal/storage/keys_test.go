package storage

import "testing"

// Regression (5.0.11 round 11): "." and empty segments were accepted, and the
// path folds them away, so "./doc" and "a//doc" named the files of "doc" and
// "a/doc". A key carried in a body (DeleteObjects, a form, the dashboard)
// reached a locked or denied object as another key.
func TestKeyProblem(t *testing.T) {
	refused := []string{"", "/a", "a\x00b", "../x", "a/../b", "./doc", "a/./b", "a/.", ".", "a//b", "//a",
		".vs", ".vs/k/null", ".ec/x", ".multipart/u", "a/.vaults3-tmp-1", ".vaults3-tmp-x"}
	for _, k := range refused {
		if KeyProblem(k) == "" {
			t.Errorf("%q accepted", k)
		}
	}
	allowed := []string{"a", "a/b", "a/", "dir/sub/", ".hidden", "a/.vs/b", "a/.ec", "...", "a..b", "a.b/c.d", "é/日"}
	for _, k := range allowed {
		if msg := KeyProblem(k); msg != "" {
			t.Errorf("%q refused: %s", k, msg)
		}
	}
}

// Regression (5.0.24 full review): a record is saved as JSON, which changed a
// key with invalid UTF-8, so a new object must not get one. KeyProblem itself
// keeps accepting it: it also decides whether a stored record's file may be
// deleted, and such an object stored before must stay deletable.
func TestNewKeyProblemRefusesInvalidUTF8(t *testing.T) {
	for _, k := range []string{"dir/\xffx", "\xc3", "a/\xed\xa0\x80"} {
		if NewKeyProblem(k) == "" {
			t.Errorf("%q accepted for a new object", k)
		}
		if msg := KeyProblem(k); msg != "" {
			t.Errorf("%q refused for a stored object: %s", k, msg)
		}
	}
	for _, k := range []string{"a", "é/日", "a/"} {
		if msg := NewKeyProblem(k); msg != "" {
			t.Errorf("%q refused: %s", k, msg)
		}
	}
	if NewKeyProblem("../x") == "" {
		t.Error("NewKeyProblem skips the KeyProblem rules")
	}
}

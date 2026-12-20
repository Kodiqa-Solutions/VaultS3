package api

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// Reclaim never found anything: the store says "not found" with an error, which
// counted as "cannot tell". It finds orphans now, and nothing else.
func TestReclaimRemovesOrphansAndNothingElse(t *testing.T) {
	h, store := newTestAPI(t)
	data := h.engine.DataDir()
	h.cfg.Storage.MetadataDir = filepath.Join(data, "metadata")
	h.cfg.Scanner.QuarantineBucket = "quarantine"
	old := time.Now().Add(-48 * time.Hour)
	for _, b := range []string{"b", "metadata", "quarantine"} {
		if err := store.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
	}
	file := func(path string) string {
		t.Helper()
		p := filepath.Join(data, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	gone := []string{file("b/orphan"), file("b/.vs/k/v9"), file(".multipart/no-such-upload/part-00001")}
	kept := []string{
		file("b/live"), file("b/.vs/k/v1"), file("b/.vs/folder/v2"), file("b/.vs/legacy/null"),
		file("b/a/b"), file("b/foo/x"), file("b/.vs/Dir/k/v7"), file("metadata/vaults3.db"), file("not-a-bucket/file"), file("quarantine/b/evil"),
	}
	for _, m := range []metadata.ObjectMeta{{Key: "live"}, {Key: "k", VersionID: "v1"}, {Key: "folder/", VersionID: "v2"}, {Key: "legacy/", VersionID: "null", Size: 4},
		{Key: "a//b"}, {Key: "Foo/x"}, {Key: "dir/k", VersionID: "v7"}} {
		m.Bucket = "b"
		var err error
		if m.VersionID == "" {
			err = store.PutObjectMeta(m)
		} else {
			err = store.PutObjectVersion(m)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	young := file("b/just-written")
	if err := os.Chtimes(young, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	run := func(q string) uint64 {
		t.Helper()
		rep, err := h.runLocalReclaim(httptest.NewRequest("POST", "/api/v1/reclaim?"+q, nil))
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Errors) > 0 {
			t.Errorf("errors: %v", rep.Errors)
		}
		return rep.Orphans
	}
	// A node that has not caught up, or cannot, removes nothing.
	plain := h.store
	h.store = unsureStore{plain, func() error { return errors.New("no leader") }}
	run("apply=true")
	h.store = plain
	part := gone[2] // of an upload only this node knows about
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Error("a part of no upload was kept")
	}
	gone = gone[:2]
	for _, p := range append(gone[:2:2], kept...) {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("a node that cannot tell removed %s", p)
		}
	}
	if n := run(""); n != uint64(len(gone)) {
		t.Errorf("dry run found %d orphans, want %d", n, len(gone))
	}
	run("apply=true")
	for _, p := range gone {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("the orphan %s is still there", strings.TrimPrefix(p, data))
		}
	}
	for _, p := range append(kept, young) {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed", strings.TrimPrefix(p, data))
		}
	}
}

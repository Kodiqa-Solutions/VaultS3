package s3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// refusingDeleteStore stands for a cluster whose state machine refuses the
// bucket delete: a write committed through another node after this node
// found the bucket empty.
type refusingDeleteStore struct {
	metadata.StoreAPI
}

func (s refusingDeleteStore) DeleteBucketObjectMeta(bucket string) error {
	return fmt.Errorf("%w: %s", metadata.ErrBucketNotEmpty, bucket)
}

// A bucket delete the metadata step refuses must leave this node's folder of
// the bucket alone. The folder used to be removed first, with the version
// files under .vs/ that the emptiness check on disk does not list.
func TestRefusedBucketDeleteKeepsTheLocalFolder(t *testing.T) {
	dir := t.TempDir()
	store, err := metadata.NewStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	dataDir := filepath.Join(dir, "data")
	fs, err := storage.NewFileSystem(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := refusingDeleteStore{store}
	auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
	ts := httptest.NewServer(NewHandler(wrapped, fs, auth, false, "", nil))
	t.Cleanup(ts.Close)
	e := &fixEnv{ts: ts, store: store, dataDir: dataDir}

	expect(t, "create", e.admin(t, http.MethodPut, "/bkt", ""), http.StatusOK, "")
	kept := filepath.Join(dataDir, "bkt", ".vs", "obj", "v1")
	if err := os.MkdirAll(filepath.Dir(kept), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("version data"), 0o644); err != nil {
		t.Fatal(err)
	}
	expect(t, "delete", e.admin(t, http.MethodDelete, "/bkt", ""), http.StatusConflict, "BucketNotEmpty")
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a refused bucket delete removed this node's files: %v", err)
	}
	if !store.BucketExists("bkt") {
		t.Error("the bucket is gone")
	}
}

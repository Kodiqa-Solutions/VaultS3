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

// goneOnCommitStore stands for a cluster where the bucket is deleted through
// another node after this node's final check of a write: the state machine (or,
// with sharded metadata, the store after asking the control group) refuses the
// object record with ErrNoSuchBucket.
type goneOnCommitStore struct {
	metadata.StoreAPI
}

func (s goneOnCommitStore) PutObjectMeta(m metadata.ObjectMeta) error {
	return fmt.Errorf("%w: %s", metadata.ErrNoSuchBucket, m.Bucket)
}

func (s goneOnCommitStore) PutObjectVersion(m metadata.ObjectMeta) error {
	return fmt.Errorf("%w: %s", metadata.ErrNoSuchBucket, m.Bucket)
}

func newClusterLikeEnv(t *testing.T, wrap func(metadata.StoreAPI) metadata.StoreAPI) *fixEnv {
	t.Helper()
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
	auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
	ts := httptest.NewServer(NewHandler(wrap(store), fs, auth, false, "", nil))
	t.Cleanup(ts.Close)
	return &fixEnv{ts: ts, store: store, dataDir: dataDir}
}

// A write whose record the cluster refuses because the bucket was deleted
// meanwhile is answered 404 NoSuchBucket, and the file it stored is removed.
// A refused record used to surface as a 503 that clients retry, and the file
// stayed in a folder nothing owned.
func TestWriteIntoABucketDeletedAtCommitIsNoSuchBucket(t *testing.T) {
	e := newClusterLikeEnv(t, func(s metadata.StoreAPI) metadata.StoreAPI { return goneOnCommitStore{s} })
	if err := e.store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	expect(t, "put", e.admin(t, http.MethodPut, "/b/obj", "data"), http.StatusNotFound, "NoSuchBucket")
	if _, err := os.Stat(filepath.Join(e.dataDir, "b", "obj")); !os.IsNotExist(err) {
		t.Errorf("the file of the refused write was left behind: %v", err)
	}

	if err := e.store.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	expect(t, "versioned put", e.admin(t, http.MethodPut, "/b/obj2", "data"), http.StatusNotFound, "NoSuchBucket")
	if entries, _ := os.ReadDir(filepath.Join(e.dataDir, "b", ".vs", "obj2")); len(entries) != 0 {
		t.Errorf("the version file of the refused write was left behind: %d files", len(entries))
	}
}

// On a cluster the bucket's folder exists only on the node that created the
// bucket and on those a write landed on. A delete served by any other node found
// no folder and answered 500 "bucket directory: ... no such file or directory".
func TestBucketDeleteWithoutALocalFolder(t *testing.T) {
	e := newClusterLikeEnv(t, func(s metadata.StoreAPI) metadata.StoreAPI { return s })
	if err := e.store.CreateBucket("nofolder"); err != nil { // the record only, as a peer's create
		t.Fatal(err)
	}
	expect(t, "delete", e.admin(t, http.MethodDelete, "/nofolder", ""), http.StatusNoContent, "")
	if e.store.BucketExists("nofolder") {
		t.Error("the bucket is still there")
	}
}

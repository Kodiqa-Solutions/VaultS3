package s3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// laggingShardStore stands for sharded metadata on a node whose copy of the
// shard lags behind its leader, as one does for seconds after a restart: its
// plain version reads miss the versions it has not applied yet, and the
// consistent read, answered by the shard's leader, has them.
type laggingShardStore struct {
	metadata.StoreAPI
	mu         sync.Mutex
	hidden     map[string]bool // version ids this node has not applied
	consistent int             // consistent version reads made
}

func (s *laggingShardStore) GetObjectVersion(bucket, key, versionID string) (*metadata.ObjectMeta, error) {
	s.mu.Lock()
	hide := s.hidden[versionID]
	s.mu.Unlock()
	if hide {
		return nil, fmt.Errorf("version not found: %s/%s?versionId=%s: %w", bucket, key, versionID, metadata.ErrRecordNotFound)
	}
	return s.StoreAPI.GetObjectVersion(bucket, key, versionID)
}

func (s *laggingShardStore) GetObjectVersionConsistent(bucket, key, versionID string) (*metadata.ObjectMeta, error) {
	s.mu.Lock()
	s.consistent++
	s.mu.Unlock()
	return s.StoreAPI.GetObjectVersion(bucket, key, versionID)
}

func newLaggingShardServer(t *testing.T) (*laggingShardStore, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	real, err := metadata.NewStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { real.Close() })
	engine, err := storage.NewFileSystem(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store := &laggingShardStore{StoreAPI: real, hidden: map[string]bool{}}
	auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
	ts := httptest.NewServer(NewHandler(store, engine, auth, false, "", nil))
	t.Cleanup(ts.Close)
	if err := real.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := real.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	return store, ts
}

// GET and HEAD ?versionId of an acknowledged version answered NoSuchVersion
// for seconds on a sharded cluster after a node restart: they read the node's
// own copy of the shard, which had not applied the version yet.
func TestVersionReadOnLaggingShardFollower(t *testing.T) {
	store, ts := newLaggingShardServer(t)
	v1 := putVersion(t, ts.URL+"/b/k", "one")
	v2 := putVersion(t, ts.URL+"/b/k", "two")
	store.mu.Lock()
	store.hidden[v1] = true
	store.mu.Unlock()

	if code, body := getBody(t, ts.URL+"/b/k?versionId="+v1); code != http.StatusOK || body != "one" {
		t.Fatalf("GET ?versionId of an acknowledged version: %d %q, want 200 \"one\"", code, body)
	}
	resp := doSigned(t, http.MethodHead, ts.URL+"/b/k?versionId="+v1, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD ?versionId of an acknowledged version: %d, want 200", resp.StatusCode)
	}
	resp = doSigned(t, http.MethodGet, ts.URL+"/b/k?attributes&versionId="+v1, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GetObjectAttributes ?versionId of an acknowledged version: %d, want 200", resp.StatusCode)
	}
	resp = doSignedWithHeaders(t, http.MethodPut, ts.URL+"/b/copy", nil, map[string]string{
		"X-Amz-Copy-Source": "/b/k?versionId=" + v1,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CopyObject from an acknowledged version: %d, want 200", resp.StatusCode)
	}

	// A version this node has is read here, with no round trip to the leader.
	store.mu.Lock()
	store.consistent = 0
	store.mu.Unlock()
	if code, body := getBody(t, ts.URL+"/b/k?versionId="+v2); code != http.StatusOK || body != "two" {
		t.Fatalf("GET ?versionId of a local version: %d %q", code, body)
	}
	store.mu.Lock()
	n := store.consistent
	store.mu.Unlock()
	if n != 0 {
		t.Fatalf("a version found on this node still asked the leader %d times", n)
	}

	// A version that does not exist anywhere is still NoSuchVersion.
	if code, _ := getBody(t, ts.URL+"/b/k?versionId=nope"); code != http.StatusNotFound {
		t.Fatalf("GET of a missing version: %d, want 404", code)
	}
}

// laggingRaftStore stands for a Raft cluster node without sharding that has
// not applied the latest writes yet: a read barrier catches it up.
type laggingRaftStore struct {
	metadata.StoreAPI
	mu       sync.Mutex
	hidden   map[string]bool
	barriers int
}

func (s *laggingRaftStore) GetObjectVersion(bucket, key, versionID string) (*metadata.ObjectMeta, error) {
	s.mu.Lock()
	hide := s.hidden[versionID]
	s.mu.Unlock()
	if hide {
		return nil, fmt.Errorf("version not found: %w", metadata.ErrRecordNotFound)
	}
	return s.StoreAPI.GetObjectVersion(bucket, key, versionID)
}

func (s *laggingRaftStore) ReadBarrier() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.barriers++
	s.hidden = map[string]bool{} // caught up with the leader
	return nil
}

func TestVersionReadOnLaggingRaftFollower(t *testing.T) {
	dir := t.TempDir()
	real, err := metadata.NewStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer real.Close()
	engine, err := storage.NewFileSystem(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store := &laggingRaftStore{StoreAPI: real, hidden: map[string]bool{}}
	auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
	ts := httptest.NewServer(NewHandler(store, engine, auth, false, "", nil))
	defer ts.Close()
	if err := real.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := real.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	v1 := putVersion(t, ts.URL+"/b/k", "one")
	store.mu.Lock()
	store.hidden[v1] = true
	store.mu.Unlock()
	if code, body := getBody(t, ts.URL+"/b/k?versionId="+v1); code != http.StatusOK || body != "one" {
		t.Fatalf("GET ?versionId on a node behind: %d %q, want 200 \"one\"", code, body)
	}
	resp := doSigned(t, http.MethodHead, ts.URL+"/b/k?versionId="+v1, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD ?versionId on a node behind: %d, want 200", resp.StatusCode)
	}
}

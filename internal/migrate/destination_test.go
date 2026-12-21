package migrate

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage/placementtest"
)

// A migration into a bucket in use replaced a locked object, its retention
// included.
func TestMigrateKeepsALockedObject(t *testing.T) {
	url := stubS3(t, map[string][]byte{"b/held": []byte("source"), "b/kept": []byte("source"), "b/expired": []byte("source")})
	store, eng := newLocal(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, m := range []metadata.ObjectMeta{
		{Key: "held", LegalHold: true},
		{Key: "kept", RetentionMode: "COMPLIANCE", RetentionUntil: now + 3600},
		{Key: "expired", RetentionMode: "COMPLIANCE", RetentionUntil: now - 3600},
	} {
		m.Bucket, m.Size = "b", 4
		if _, _, err := eng.PutObject("b", m.Key, strings.NewReader("here"), 4); err != nil {
			t.Fatal(err)
		}
		if err := store.PutObjectMeta(m); err != nil {
			t.Fatal(err)
		}
	}
	m, src := NewManager(store, eng), newSource(url, "a", "s", "us-east-1", 5, true)
	for key, locked := range map[string]bool{"held": true, "kept": true, "expired": false} {
		err := m.copyOne(src, "b", ObjectInfo{Key: key, Size: 6})
		if (err != nil) != locked || locked && retryable(err) {
			t.Errorf("%s: %v", key, err)
		}
		size, serr := eng.ObjectSize("b", key)
		if want := map[bool]int64{true: 4, false: 6}[locked]; serr != nil || size != want {
			t.Errorf("%s holds %d bytes (%v), want %d", key, size, serr, want)
		}
	}
}

// A source that sends no length and stalls at the listed one must not keep the
// key locked: replica repair waits for that lock.
func TestStalledSourceDoesNotLockTheKey(t *testing.T) {
	finish := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
		w.(http.Flusher).Flush() // chunked, and no end yet
		<-finish
	}))
	defer srv.Close()
	store, eng := newLocal(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	m := NewManager(store, eng)
	done := make(chan error, 1)
	go func() {
		done <- m.copyOne(newSource(srv.URL, "a", "s", "us-east-1", 5, true), "b", ObjectInfo{Key: "k", Size: 1000})
	}()
	arrived := func() bool {
		tmp, _ := filepath.Glob(filepath.Join(eng.DataDir(), "b", ".vaults3-tmp-*"))
		for _, f := range tmp {
			if fi, err := os.Stat(f); err == nil && fi.Size() == 1000 {
				return true
			}
		}
		return false
	}
	for end := time.Now().Add(10 * time.Second); !arrived(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			close(finish)
			t.Fatal("the listed bytes never arrived")
		}
	}
	unlock, free := storage.TryLockObjectKey("b", "k")
	if free {
		unlock()
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Error("the key was locked while the source stalled")
	}
}

// lockingStore puts an object under legal hold, or stops answering, after the
// first look at it.
type lockingStore struct {
	metadata.StoreAPI
	reads int
	then  func() (*metadata.ObjectMeta, error)
}

func (s *lockingStore) GetObjectMetaConsistent(b, k string) (*metadata.ObjectMeta, error) {
	if s.reads++; s.reads > 1 {
		return s.then()
	}
	return s.StoreAPI.GetObjectMetaConsistent(b, k)
}

func TestMigrateChecksTheLockAgainBeforeReplacing(t *testing.T) {
	url := stubS3(t, map[string][]byte{"b/k": []byte("source")})
	for name, then := range map[string]func() (*metadata.ObjectMeta, error){
		"held meanwhile": func() (*metadata.ObjectMeta, error) { return &metadata.ObjectMeta{LegalHold: true}, nil },
		"cannot tell":    func() (*metadata.ObjectMeta, error) { return nil, metadata.ErrShardUnavailable },
	} {
		store, eng := newLocal(t)
		if err := store.CreateBucket("b"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := eng.PutObject("b", "k", strings.NewReader("here"), 4); err != nil {
			t.Fatal(err)
		}
		m := NewManager(&lockingStore{StoreAPI: store, then: then}, eng)
		if err := m.copyOne(newSource(url, "a", "s", "us-east-1", 5, true), "b", ObjectInfo{Key: "k", Size: 6}); err == nil {
			t.Errorf("%s: the copy succeeded", name)
		}
		if size, err := eng.ObjectSize("b", "k"); err != nil || size != 4 {
			t.Errorf("%s: the object was replaced (%d bytes, %v)", name, size, err)
		}
	}
}

// In a bucket with versioning a key that is new here is copied, and one that
// exists keeps its history.
func TestMigrateIntoABucketWithVersioning(t *testing.T) {
	url := stubS3(t, map[string][]byte{"b/new": []byte("source"), "b/old": []byte("source")})
	store, eng := newLocal(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "old", VersionID: "v1", IsLatest: true, Size: 4}); err != nil {
		t.Fatal(err)
	}
	m, src := NewManager(store, eng), newSource(url, "a", "s", "us-east-1", 5, true)
	if err := m.copyOne(src, "b", ObjectInfo{Key: "new", Size: 6}); err != nil {
		t.Errorf("a new key: %v", err)
	}
	if err := m.copyOne(src, "b", ObjectInfo{Key: "old", Size: 6}); err == nil || retryable(err) {
		t.Errorf("an existing key: %v", err)
	}
	if cur, err := store.GetObjectMeta("b", "old"); err != nil || cur.VersionID != "v1" || eng.ObjectExists("b", "old") {
		t.Errorf("the existing object was replaced: %+v %v", cur, err)
	}
}

func TestMigrateRefusesContentUnderAFolderNameAndKeepsTheDefaultRetention(t *testing.T) {
	url := stubS3(t, map[string][]byte{"b/reports/": []byte("content"), "b/doc": []byte("source")})
	store, eng := newLocal(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketDefaultRetention("b", "COMPLIANCE", 30); err != nil {
		t.Fatal(err)
	}
	m, src := NewManager(store, eng), newSource(url, "a", "s", "us-east-1", 5, true)
	if err := m.copyOne(src, "b", ObjectInfo{Key: "reports/", Size: 7}); err == nil || retryable(err) {
		t.Errorf("content under a folder name: %v", err)
	}
	if err := m.copyOne(src, "b", ObjectInfo{Key: "doc", Size: 6}); err != nil {
		t.Fatal(err)
	}
	if d, err := store.GetObjectMeta("b", "doc"); err != nil || !metadata.Locked(d) {
		t.Errorf("no retention on a migrated object: %+v %v", d, err)
	}
}

// On a cluster a migrated object was on one node only until the replica repair ran.
// One that is refused is not sent.
func TestMigratedObjectIsCopiedToTheOtherNodes(t *testing.T) {
	url := stubS3(t, map[string][]byte{"b/one": []byte("source"), "b/held": []byte("source")})
	store, eng := newLocal(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "held", Size: 4, LegalHold: true}); err != nil {
		t.Fatal(err)
	}
	m, src := NewManager(store, eng), newSource(url, "a", "s", "us-east-1", 5, true)
	placement, sent := placementtest.Watch(t, store)
	m.SetPlacement(placement)
	if err := m.copyOne(src, "b", ObjectInfo{Key: "one", Size: 6}); err != nil {
		t.Fatal(err)
	}
	if err := m.copyOne(src, "b", ObjectInfo{Key: "held", Size: 6}); err == nil {
		t.Error("a locked object was replaced")
	}
	if got := sent(); len(got) != 1 || got[0] != "b/one@" {
		t.Errorf("sent %v", got)
	}
}

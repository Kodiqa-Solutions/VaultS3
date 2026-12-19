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

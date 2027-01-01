package bucketkeys

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// removeDefaultEncryption does what DeleteBucketEncryption does to the record:
// the algorithm goes, the keys stay for the objects already sealed with them.
func removeDefaultEncryption(t *testing.T, store *metadata.Store, bucket string) {
	t.Helper()
	cfg, err := store.GetEncryptionConfig(bucket)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SSEAlgorithm = ""
	if err := store.PutEncryptionConfig(bucket, *cfg); err != nil {
		t.Fatal(err)
	}
}

// Enabling or rotating from the dashboard after DeleteBucketEncryption wrote a
// new key over version 1, which the objects encrypted before still name, so
// none of them could be read again.
func TestReenableAfterDefaultEncryptionRemovedKeepsOldKeys(t *testing.T) {
	for _, action := range []string{"enable", "rotate"} {
		t.Run(action, func(t *testing.T) {
			store := newTestStore(t)
			store.CreateBucket("b")
			mgr, _ := NewManager(store, bytes.Repeat([]byte{7}, 32))
			if err := mgr.EnableBucket("b"); err != nil {
				t.Fatal(err)
			}
			sealed, enc, err := mgr.Encrypt("b", []byte("before"))
			if err != nil || !enc {
				t.Fatalf("encrypt: %v %v", enc, err)
			}
			removeDefaultEncryption(t, store, "b")
			if pt, err := mgr.Decrypt("b", sealed); err != nil || string(pt) != "before" {
				t.Fatalf("read after removing the default: %q %v", pt, err)
			}

			if action == "enable" {
				err = mgr.EnableBucket("b")
			} else {
				err = mgr.Rotate("b")
			}
			if err != nil {
				t.Fatal(err)
			}
			if pt, err := mgr.Decrypt("b", sealed); err != nil || string(pt) != "before" {
				t.Fatalf("an object encrypted before the re-%s can no longer be read: %q %v", action, pt, err)
			}
			cfg, _ := store.GetEncryptionConfig("b")
			if cfg.KeyVersion != 2 || cfg.SSEAlgorithm != "AES256" || len(cfg.WrappedDEKs) != 2 {
				t.Fatalf("after re-%s: version %d algorithm %q keys %d, want a new version 2 next to 1",
					action, cfg.KeyVersion, cfg.SSEAlgorithm, len(cfg.WrappedDEKs))
			}
			again, _, err := mgr.Encrypt("b", []byte("after"))
			if err != nil {
				t.Fatal(err)
			}
			if pt, err := mgr.Decrypt("b", again); err != nil || string(pt) != "after" {
				t.Fatalf("new object: %q %v", pt, err)
			}
		})
	}
}

// pausingStore holds the first key-record write until released, so a second
// key change can be started while the first has read the record and not yet
// written it back.
type pausingStore struct {
	*metadata.Store
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (p *pausingStore) PutEncryptionConfig(bucket string, cfg metadata.BucketEncryptionConfig) error {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return p.Store.PutEncryptionConfig(bucket, cfg)
}

// Two rotates at once both read version 1 and both wrote version 2, the second
// key over the first, so objects sealed with the first in between were lost.
func TestConcurrentRotatesNeverReuseAVersion(t *testing.T) {
	base := newTestStore(t)
	base.CreateBucket("b")
	mk := bytes.Repeat([]byte{7}, 32)
	setup, _ := NewManager(base, mk)
	if err := setup.EnableBucket("b"); err != nil {
		t.Fatal(err)
	}
	ps := &pausingStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	mgr, _ := NewManager(ps, mk)

	first := make(chan error, 1)
	go func() { first <- mgr.Rotate("b") }()
	<-ps.entered
	second := make(chan error, 1)
	go func() { second <- mgr.Rotate("b") }()
	// Unguarded, the second rotate finishes here, while the first is paused
	// with version 2 in hand. Guarded, it waits for the first.
	select {
	case err := <-second:
		second <- err
	case <-time.After(300 * time.Millisecond):
	}
	close(ps.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	cfg, _ := base.GetEncryptionConfig("b")
	if cfg.KeyVersion != 3 || len(cfg.WrappedDEKs) != 3 {
		t.Fatalf("two rotates from version 1 left version %d with %d keys, want 3 and 3", cfg.KeyVersion, len(cfg.WrappedDEKs))
	}
}

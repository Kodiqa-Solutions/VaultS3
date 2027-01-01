package s3

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketkeys"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// pauseEncStore holds the first encryption-record write until released.
type pauseEncStore struct {
	*metadata.Store
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (p *pauseEncStore) PutEncryptionConfig(bucket string, cfg metadata.BucketEncryptionConfig) error {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return p.Store.PutEncryptionConfig(bucket, cfg)
}

// A PutBucketEncryption (a Terraform apply, say) that had read the record
// before a rotate wrote it back after, putting KeyVersion back to 1 and
// dropping the new key that objects were already sealed with.
func TestPutBucketEncryptionDoesNotUndoAConcurrentRotate(t *testing.T) {
	base, err := metadata.NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close() })
	base.CreateBucket("b")
	mgr, _ := bucketkeys.NewManager(base, bytes.Repeat([]byte{7}, 32))
	base.PutEncryptionConfig("b", metadata.BucketEncryptionConfig{SSEAlgorithm: "AES256"})
	if err := mgr.EnableBucket("b"); err != nil {
		t.Fatal(err)
	}

	ps := &pauseEncStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	h := &BucketHandler{store: ps, keyMgr: mgr, perBucketMode: true}
	body := `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault>` +
		`<SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`
	put := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.PutBucketEncryption(w, httptest.NewRequest(http.MethodPut, "/b?encryption", strings.NewReader(body)), "b")
		put <- w.Code
	}()
	<-ps.entered
	rotated := make(chan error, 1)
	go func() { rotated <- mgr.Rotate("b") }()
	// Unguarded, the rotate commits here, between the handler's read and its
	// write. Guarded, it waits for the handler.
	select {
	case err := <-rotated:
		rotated <- err
	case <-time.After(300 * time.Millisecond):
	}
	close(ps.release)
	if code := <-put; code != http.StatusOK {
		t.Fatalf("PutBucketEncryption: %d", code)
	}
	if err := <-rotated; err != nil {
		t.Fatal(err)
	}
	cfg, _ := base.GetEncryptionConfig("b")
	if cfg.KeyVersion != 2 || len(cfg.WrappedDEKs) != 2 || cfg.SSEAlgorithm != "AES256" {
		t.Fatalf("after a rotate next to PutBucketEncryption: version %d keys %d algorithm %q, want 2, 2, AES256",
			cfg.KeyVersion, len(cfg.WrappedDEKs), cfg.SSEAlgorithm)
	}
}

type barrierFailStore struct{ *encAlgoStore }

func (barrierFailStore) ReadBarrier() error { return errNotFoundForTest }

// A cluster node that cannot catch up must not write back the record it holds,
// which may be older than a rotate made through another node.
func TestPutBucketEncryptionRefusesWhenItCannotCatchUp(t *testing.T) {
	h := &BucketHandler{store: barrierFailStore{newEncAlgoStore()}, perBucketMode: true}
	body := `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault>` +
		`<SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`
	w := httptest.NewRecorder()
	h.PutBucketEncryption(w, httptest.NewRequest(http.MethodPut, "/b?encryption", strings.NewReader(body)), "b")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", w.Code)
	}
	w = httptest.NewRecorder()
	h.DeleteBucketEncryption(w, httptest.NewRequest(http.MethodDelete, "/b?encryption", nil), "b")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("delete: got %d, want 503", w.Code)
	}
}

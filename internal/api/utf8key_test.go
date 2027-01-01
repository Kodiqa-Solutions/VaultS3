package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metrics"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// recordingEngine notes each key written and stores nothing, so the test does
// not depend on whether the disk accepts the name.
type recordingEngine struct {
	storage.Engine
	mu   sync.Mutex
	keys []string
}

func (e *recordingEngine) PutObject(bucket, key string, r io.Reader, size int64) (int64, string, error) {
	n, _ := io.Copy(io.Discard, r)
	e.mu.Lock()
	e.keys = append(e.keys, key)
	e.mu.Unlock()
	return n, `"d41d8cd98f00b204e9800998ecf8427e"`, nil
}

// Regression (5.0.24 full review): the dashboard upload stored a key with
// invalid UTF-8, whose JSON record then named another key.
func TestDashboardUploadRefusesInvalidUTF8Key(t *testing.T) {
	dir := t.TempDir()
	store, err := metadata.NewStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	base, err := storage.NewFileSystem(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	engine := &recordingEngine{Engine: base}
	cfg := &config.Config{}
	cfg.Auth.AdminAccessKey = "admin"
	cfg.Auth.AdminSecretKey = "secret"
	h := NewAPIHandler(store, engine, metrics.NewCollector(store, engine), cfg, NewActivityLog())
	if err := store.CreateBucket("vault"); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "bad\xff.txt")
	part.Write([]byte("x"))
	part, _ = mw.CreateFormFile("file", "good.txt")
	part.Write([]byte("y"))
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/buckets/vault/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+getToken(t, h))
	rr := httptest.NewRecorder()
	h.handleUpload(rr, req, "vault")

	for _, k := range engine.keys {
		if k == "bad\xff.txt" {
			t.Errorf("the invalid key was written: %q", k)
		}
	}
	if m, err := store.GetObjectMeta("vault", "bad\xff.txt"); err == nil && m != nil {
		t.Error("a record was stored for the invalid key")
	}
	if m, err := store.GetObjectMeta("vault", "good.txt"); err != nil || m == nil {
		t.Errorf("the valid file of the same upload was not stored: %v (%s)", err, rr.Body.String())
	}
}

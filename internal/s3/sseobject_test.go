package s3

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketkeys"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// sealedServer is fullServer with encryption on in per-bucket mode, the way
// server.go wires it, optionally with compression as the outer engine.
func sealedServer(t *testing.T, compressed bool) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	store, err := metadata.NewStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fs, err := storage.NewFileSystem(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	pe, err := storage.NewPerBucketEngine(fs, nil)
	if err != nil {
		t.Fatal(err)
	}
	km, err := bucketkeys.NewManager(store, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	pe.SetManager(km)
	var engine storage.Engine = pe
	if compressed {
		engine = storage.NewCompressedEngine(pe)
	}
	auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
	h := NewHandler(store, engine, auth, true, "", nil)
	h.SetPerBucketMode(true)
	h.SetSealProbe(pe.ObjectSealed)
	h.SetKeyManager(km)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

// GET and HEAD claimed x-amz-server-side-encryption: AES256 for every object in
// a bucket that has encryption configured now, also for one written while the
// bucket's encryption was removed, which is plaintext on disk. The claim comes
// from the stored object now; objects that really are encrypted keep it.
func TestSSEHeaderDescribesTheObjectNotTheBucket(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, versioned := range []bool{false, true} {
			t.Run(fmt.Sprintf("compressed=%v/versioned=%v", compressed, versioned), func(t *testing.T) {
				ts := sealedServer(t, compressed)
				call(t, ts, "PUT", "/mix", "").must(t, "create")
				if versioned {
					call(t, ts, "PUT", "/mix?versioning", `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`).must(t, "versioning")
				}
				body := strings.Repeat("plain text compresses well ", 200)
				call(t, ts, "PUT", "/mix?encryption", sseOn).must(t, "encrypt")
				call(t, ts, "PUT", "/mix/before", body).must(t, "put while encrypted")
				if r := call(t, ts, "DELETE", "/mix?encryption", ""); r.code != 204 {
					t.Fatalf("delete encryption: %d", r.code)
				}
				call(t, ts, "PUT", "/mix/plain", body).must(t, "put while off")
				call(t, ts, "PUT", "/mix?encryption", sseOn).must(t, "encrypt again")
				call(t, ts, "PUT", "/mix/after", body).must(t, "put while on again")

				for key, want := range map[string]bool{"before": true, "plain": false, "after": true} {
					for _, method := range []string{"GET", "HEAD"} {
						r := call(t, ts, method, "/mix/"+key, "")
						if r.code != 200 {
							t.Fatalf("%s %s: %d %s", method, key, r.code, r.body)
						}
						if method == "GET" && r.body != body {
							t.Fatalf("GET %s returned other bytes", key)
						}
						if got := r.header.Get("X-Amz-Server-Side-Encryption") == "AES256"; got != want {
							t.Errorf("%s %s: x-amz-server-side-encryption set %v, want %v", method, key, got, want)
						}
					}
				}
			})
		}
	}
}

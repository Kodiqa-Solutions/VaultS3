package s3

import (
	"crypto/md5"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// openingEngine runs hook once, when a read of the key opens its data: after
// the reader has read the record, before it has the file.
type openingEngine struct {
	storage.Engine
	key   string
	fired atomic.Bool
	hook  func()
}

func (e *openingEngine) GetObject(bucket, key string) (storage.ReadSeekCloser, int64, error) {
	if key == e.key && e.hook != nil && e.fired.CompareAndSwap(false, true) {
		e.hook()
	}
	return e.Engine.GetObject(bucket, key)
}

func (e *openingEngine) GetObjectVersion(bucket, key, version string) (storage.ReadSeekCloser, int64, error) {
	if key == e.key && e.hook != nil && e.fired.CompareAndSwap(false, true) {
		e.hook()
	}
	return e.Engine.GetObjectVersion(bucket, key, version)
}

func newOpeningServer(t *testing.T) (*metadata.Store, *openingEngine, *httptest.Server) {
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
	eng := &openingEngine{Engine: fs, key: "k"}
	ts := httptest.NewServer(NewHandler(store, eng, NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil), false, "", nil))
	t.Cleanup(ts.Close)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	return store, eng, ts
}

func mustStatus(t *testing.T, resp *http.Response, want int, what string) {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s: %d %s", what, resp.StatusCode, body)
	}
}

// Issue #67: a GET read the record, an overwrite replaced the file, and the GET
// opened the new file and sent it under the previous object's ETag.
func TestAGetDuringAnOverwriteSendsTheBodyOfItsETag(t *testing.T) {
	_, eng, ts := newOpeningServer(t)
	mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte(strings.Repeat("old ", 64))), 200, "first put")
	newer := []byte(strings.Repeat("new ", 64))
	eng.hook = func() { mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", newer), 200, "overwrite") }

	resp := doSigned(t, http.MethodGet, ts.URL+"/b/k", nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !eng.fired.Load() {
		t.Fatal("the overwrite did not run inside the read")
	}
	sum := md5.Sum(body)
	if got := strings.Trim(resp.Header.Get("ETag"), `"`); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("status %d: body %.8q... sent under ETag %s, which is not its MD5 %x", resp.StatusCode, body, got, sum)
	}
}

// The file opened may be a later write's that was deleted since: the read
// answers what is there now, not those bytes under the first record.
func TestAGetDuringAnOverwriteAndDeleteAnswersTheDelete(t *testing.T) {
	_, eng, ts := newOpeningServer(t)
	mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte("old old old")), 200, "first put")
	eng.hook = func() {
		mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte("new new new")), 200, "overwrite")
		mustStatus(t, doSigned(t, http.MethodDelete, ts.URL+"/b/k", nil), 204, "delete")
	}
	resp := doSigned(t, http.MethodGet, ts.URL+"/b/k", nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		sum := md5.Sum(body)
		if got := strings.Trim(resp.Header.Get("ETag"), `"`); got != hex.EncodeToString(sum[:]) {
			t.Fatalf("body %q sent under ETag %s, not its own", body, got)
		}
	} else if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d %s", resp.StatusCode, body)
	}
}

// With versioning suspended the null version is replaced in place, so a read of
// it by version id has the same window.
func TestAGetOfTheNullVersionDuringAnOverwriteSendsTheBodyOfItsETag(t *testing.T) {
	store, eng, ts := newOpeningServer(t)
	mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte("old null version")), 200, "first put")
	if err := store.SetBucketVersioning("b", "Suspended"); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte("null version one")), 200, "suspended put")
	eng.hook = func() {
		mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte("null version two!")), 200, "overwrite")
	}
	resp := doSigned(t, http.MethodGet, ts.URL+"/b/k?versionId=null", nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !eng.fired.Load() {
		t.Skip("the null version is not read through the plain path here")
	}
	if resp.StatusCode == http.StatusOK {
		sum := md5.Sum(body)
		if got := strings.Trim(resp.Header.Get("ETag"), `"`); got != hex.EncodeToString(sum[:]) {
			t.Fatalf("body %q sent under ETag %s, not its own", body, got)
		}
	} else if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d %s", resp.StatusCode, body)
	}
}

// A copy read its source's record, the source was overwritten, and the copy
// stored the new bytes with the old object's type, metadata and checksums.
func TestACopyDuringAnOverwriteOfItsSourceKeepsBytesAndRecordTogether(t *testing.T) {
	_, eng, ts := newOpeningServer(t)
	mustStatus(t, doSignedWithHeaders(t, http.MethodPut, ts.URL+"/b/k", []byte("old source bytes"), map[string]string{"Content-Type": "text/old"}), 200, "first put")
	eng.hook = func() {
		mustStatus(t, doSignedWithHeaders(t, http.MethodPut, ts.URL+"/b/k", []byte("NEW SOURCE BYTES!"), map[string]string{"Content-Type": "text/new"}), 200, "overwrite")
	}
	resp := doSignedWithHeaders(t, http.MethodPut, ts.URL+"/b/dst", nil, map[string]string{"X-Amz-Copy-Source": "/b/k"})
	cbody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !eng.fired.Load() {
		t.Fatal("the overwrite did not run inside the copy")
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return // refused, to be sent again
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("copy: %d %s", resp.StatusCode, cbody)
	}
	g := doSigned(t, http.MethodGet, ts.URL+"/b/dst", nil)
	body, _ := io.ReadAll(g.Body)
	g.Body.Close()
	want := "text/old"
	if strings.HasPrefix(string(body), "NEW") {
		want = "text/new"
	}
	if got := g.Header.Get("Content-Type"); got != want {
		t.Fatalf("the copy holds %q under the type %s of the other object", body, got)
	}
}

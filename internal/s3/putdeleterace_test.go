package s3

import (
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// pausingEngine stops one write of a key after its file is in place and before
// the caller records it, which is the moment a delete of the same key must not
// get in.
type pausingEngine struct {
	storage.Engine
	key     string
	fired   atomic.Bool
	stored  chan struct{} // closed when the paused write's file is in place
	proceed chan struct{} // closed to let it record
	// before pauses the write before the engine reads its body instead, when
	// the request has made its first checks and holds no commit lock yet.
	before bool
	off    atomic.Bool // set while writes of the key should pass
}

func (p *pausingEngine) pause(key string) {
	if key != p.key || p.off.Load() {
		return
	}
	// Not a sync.Once: it would hold every other write of the key too.
	if p.fired.CompareAndSwap(false, true) {
		close(p.stored)
		<-p.proceed
	}
}

func (p *pausingEngine) PutObject(bucket, key string, r io.Reader, size int64) (int64, string, error) {
	if p.before {
		p.pause(key)
	}
	n, etag, err := p.Engine.PutObject(bucket, key, r, size)
	if err == nil && !p.before {
		p.pause(key)
	}
	return n, etag, err
}

func (p *pausingEngine) PutObjectVersion(bucket, key, version string, r io.Reader, size int64) (int64, string, error) {
	if p.before {
		p.pause(key)
	}
	n, etag, err := p.Engine.PutObjectVersion(bucket, key, version, r, size)
	if err == nil && !p.before {
		p.pause(key)
	}
	return n, etag, err
}

// A delete of a key while an upload of it has its file in place but not yet its
// record: the delete waits for the record, so the key ends up either with the
// new object, readable, or with nothing. In the other order the delete removed
// the file and then the upload recorded an object with no data.
func TestDeleteDuringAnUploadsRecordLeavesNoObjectWithoutData(t *testing.T) {
	for _, versioning := range []string{"", "Enabled", "Suspended"} {
		t.Run("versioning="+versioning, func(t *testing.T) {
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
			engine := &pausingEngine{Engine: fs, key: "k", stored: make(chan struct{}), proceed: make(chan struct{})}
			auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
			ts := httptest.NewServer(NewHandler(store, engine, auth, false, "", nil))
			t.Cleanup(ts.Close)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			if versioning != "" {
				if err := store.SetBucketVersioning("b", versioning); err != nil {
					t.Fatal(err)
				}
			}
			url := ts.URL + "/b/k"

			put := make(chan int, 1)
			go func() { code, _, _ := status(t, http.MethodPut, url, "new data", nil); put <- code }()
			select {
			case <-engine.stored:
			case <-time.After(20 * time.Second):
				t.Fatal("the upload never stored its file")
			}
			del := make(chan int, 1)
			go func() { code, _, _ := status(t, http.MethodDelete, url, "", nil); del <- code }()
			select {
			case code := <-del:
				t.Errorf("the delete did not wait for the upload's record: %d", code)
				del <- code
			case <-time.After(300 * time.Millisecond):
			}
			close(engine.proceed)
			for name, ch := range map[string]chan int{"put": put, "delete": del} {
				select {
				case code := <-ch:
					if code >= 300 {
						t.Errorf("%s: %d", name, code)
					}
				case <-time.After(20 * time.Second):
					t.Fatalf("%s never answered", name)
				}
			}
			m, merr := store.GetObjectMeta("b", "k")
			code, _, body := status(t, http.MethodGet, url, "", nil)
			listed := merr == nil && m != nil && !m.DeleteMarker
			if listed && (code != http.StatusOK || body != "new data") {
				t.Errorf("listed (%+v) but GET is %d %q", m, code, body)
			}
			if !listed && code != http.StatusNotFound {
				t.Errorf("not listed but GET is %d", code)
			}
		})
	}
}

// Many uploads and deletes of one key at once, in each versioning state: the
// current record always has its data.
func TestPutsAndDeletesOfOneKeyKeepRecordAndData(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	for _, versioning := range []string{"", "Enabled", "Suspended"} {
		bucket := "s" + strings.ToLower(versioning)
		if err := store.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		if versioning != "" {
			if err := store.SetBucketVersioning(bucket, versioning); err != nil {
				t.Fatal(err)
			}
		}
		url := ts.URL + "/" + bucket + "/k"
		for round := 0; round < 30; round++ {
			var wg sync.WaitGroup
			for w := 0; w < 4; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					if w%2 == 0 {
						status(t, http.MethodPut, url, strings.Repeat("x", 1+w+round), nil)
					} else {
						status(t, http.MethodDelete, url, "", nil)
					}
				}(w)
			}
			wg.Wait()
			m, err := store.GetObjectMeta(bucket, "k")
			if err != nil || m == nil || m.DeleteMarker {
				continue
			}
			if code, _, body := status(t, http.MethodGet, url, "", nil); code != http.StatusOK || int64(len(body)) != m.Size {
				t.Fatalf("versioning %q round %d: listed with %d bytes, GET %d with %d bytes", versioning, round, m.Size, code, len(body))
			}
		}
	}
}

// The bucket's versioning changes while an upload is still sending, and a
// delete or another upload of the key lands before it ends. The upload chose
// where its data goes, and the shape of its record, from the state it read
// when it began: an upload begun without versioning wrote a record with no
// version id over the latest pointer of a bucket now versioned, hiding the
// delete marker or the newer version, with the version list saying otherwise.
func TestVersioningChangedDuringAnUpload(t *testing.T) {
	type step struct{ from, to, then string }
	var steps []step
	for _, ft := range [][2]string{{"", "Enabled"}, {"", "Suspended"}, {"Enabled", "Suspended"}, {"Suspended", "Enabled"}} {
		for _, then := range []string{"delete", "put"} {
			steps = append(steps, step{ft[0], ft[1], then})
		}
	}
	for _, st := range steps {
		t.Run(st.from+"-"+st.to+"-"+st.then, func(t *testing.T) {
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
			engine := &pausingEngine{Engine: fs, key: "k", before: true, stored: make(chan struct{}), proceed: make(chan struct{})}
			engine.off.Store(true)
			auth := NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil)
			ts := httptest.NewServer(NewHandler(store, engine, auth, false, "", nil))
			t.Cleanup(ts.Close)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			if st.from != "" {
				if err := store.SetBucketVersioning("b", st.from); err != nil {
					t.Fatal(err)
				}
			}
			url := ts.URL + "/b/k"
			if code, _, _ := status(t, http.MethodPut, url, "old data", nil); code != 200 {
				t.Fatalf("setup: %d", code)
			}
			engine.off.Store(false)
			first := make(chan int, 1)
			go func() { code, _, _ := status(t, http.MethodPut, url, "first upload", nil); first <- code }()
			select {
			case <-engine.stored:
			case <-time.After(20 * time.Second):
				t.Fatal("the upload never began")
			}
			if err := store.SetBucketVersioning("b", st.to); err != nil {
				t.Fatal(err)
			}
			if st.then == "delete" {
				if code, _, _ := status(t, http.MethodDelete, url, "", nil); code != 204 {
					t.Fatalf("delete: %d", code)
				}
			} else if code, _, _ := status(t, http.MethodPut, url, "second upload", nil); code != 200 {
				t.Fatalf("second upload: %d", code)
			}
			close(engine.proceed)
			code := <-first
			if code != 200 && code != http.StatusConflict {
				t.Errorf("first upload: %d, want 200 or 409", code)
			}
			checkKeyConsistent(t, store, fs, "b", "k")
		})
	}
}

// checkKeyConsistent: the latest pointer and the version records agree on
// which object is current, and every record has its own data.
func checkKeyConsistent(t *testing.T, store *metadata.Store, engine storage.Engine, bucket, key string) {
	t.Helper()
	read := func(version string, plain bool) (string, bool) {
		var rc storage.ReadSeekCloser
		var err error
		if plain {
			rc, _, err = engine.GetObject(bucket, key)
		} else {
			rc, _, err = engine.GetObjectVersion(bucket, key, version)
		}
		if err != nil {
			return "", false
		}
		defer func() { _ = rc.Close() }()
		b, _ := io.ReadAll(rc)
		return string(b), true
	}
	etag := func(s string) string { return fmt.Sprintf("%q", fmt.Sprintf("%x", md5.Sum([]byte(s)))) }
	p, perr := store.GetObjectMeta(bucket, key)
	versions, _, err := store.ListObjectVersions(bucket, key, "", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	var latest []metadata.ObjectMeta
	for _, v := range versions {
		if v.Key != key {
			continue
		}
		if v.IsLatest {
			latest = append(latest, v)
		}
		if v.DeleteMarker {
			continue
		}
		// A null version adopted from before versioning keeps its data at the
		// plain path.
		data, ok := read(v.VersionID, false)
		if !ok && v.VersionID == "null" {
			data, ok = read("", true)
		}
		if !ok || etag(data) != v.ETag {
			t.Errorf("version %s (%s) has data %q (%v)", v.VersionID, v.ETag, data, ok)
		}
	}
	if perr != nil || p == nil {
		if len(latest) > 0 {
			t.Errorf("no latest pointer, but versions marked latest: %+v", latest)
		}
		return
	}
	if p.VersionID == "" {
		if len(latest) > 0 {
			t.Errorf("the pointer names an object without a version, but %d versions say they are latest, the first %s (marker %v)", len(latest), latest[0].VersionID, latest[0].DeleteMarker)
		}
		if data, ok := read("", true); !p.DeleteMarker && (!ok || etag(data) != p.ETag) {
			t.Errorf("the current object has data %q (%v), record %s", data, ok, p.ETag)
		}
		return
	}
	if len(latest) != 1 || latest[0].VersionID != p.VersionID {
		t.Errorf("the pointer names version %s, the versions marked latest are %+v", p.VersionID, latest)
	}
}

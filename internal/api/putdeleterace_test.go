package api

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// pausingEngine stops one write of a key after its file is in place and before
// the caller records it.
type pausingEngine struct {
	storage.Engine
	key     string
	fired   atomic.Bool // not a sync.Once: it would hold every other write of the key too
	stored  chan struct{}
	proceed chan struct{}
	// before pauses the write before the engine reads its body instead, when
	// the upload has made its first checks and holds no commit lock yet.
	before bool
}

func (p *pausingEngine) pause(key string) {
	if key == p.key && p.fired.CompareAndSwap(false, true) {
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

// A dashboard delete while a dashboard upload of the key has its file in place
// but not its record waits for the record: the key ends up with the new object,
// readable, or with nothing, never with a record and no data.
func TestConsoleDeleteDuringAnUploadsRecordLeavesNoObjectWithoutData(t *testing.T) {
	for _, versioning := range []string{"", "Enabled", "Suspended"} {
		t.Run("versioning="+versioning, func(t *testing.T) {
			h, store := newTestAPI(t)
			tok := getToken(t, h)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			if versioning != "" {
				if err := store.SetBucketVersioning("b", versioning); err != nil {
					t.Fatal(err)
				}
			}
			put := func(content string) int {
				var body bytes.Buffer
				mw := multipart.NewWriter(&body)
				fw, _ := mw.CreateFormFile("file", "k")
				_, _ = fw.Write([]byte(content))
				_ = mw.Close()
				req := httptest.NewRequest(http.MethodPost, "/api/v1/buckets/b/upload", &body)
				req.Header.Set("Content-Type", mw.FormDataContentType())
				req.Header.Set("Authorization", "Bearer "+tok)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				return rr.Code
			}
			// An object for the delete to find, so it removes data.
			if code := put("old data"); code >= 300 {
				t.Fatalf("setup upload: %d", code)
			}
			engine := &pausingEngine{Engine: h.engine, key: "k", stored: make(chan struct{}), proceed: make(chan struct{})}
			h.engine = engine
			upload := make(chan int, 1)
			go func() { upload <- put("new data") }()
			select {
			case <-engine.stored:
			case <-time.After(20 * time.Second):
				t.Fatal("the upload never stored its file")
			}
			del := make(chan error, 1)
			go func() { del <- h.consoleDeleteObject("b", "k") }()
			select {
			case err := <-del:
				t.Errorf("the delete did not wait for the upload's record: %v", err)
				del <- err
			case <-time.After(300 * time.Millisecond):
			}
			close(engine.proceed)
			if code := <-upload; code >= 300 {
				t.Errorf("upload: %d", code)
			}
			<-del // errObjectNotFound when it ran first is fine
			m, merr := store.GetObjectMeta("b", "k")
			if merr != nil || m == nil || m.DeleteMarker {
				return
			}
			var rc io.ReadCloser
			var err error
			if m.VersionID != "" {
				rc, _, err = engine.GetObjectVersion("b", "k", m.VersionID)
			} else {
				rc, _, err = engine.GetObject("b", "k")
			}
			if err != nil {
				t.Fatalf("listed (%+v) but its data is gone: %v", m, err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if string(got) != "new data" {
				t.Errorf("listed with %q", got)
			}
		})
	}
}

// The bucket's versioning changes while a dashboard upload is still sending,
// and a delete or another upload of the key lands before it ends: the upload
// must not write the record shape of the state it began in over the new one.
func TestVersioningChangedDuringAConsoleUpload(t *testing.T) {
	for _, ft := range [][2]string{{"", "Enabled"}, {"", "Suspended"}, {"Enabled", "Suspended"}, {"Suspended", "Enabled"}} {
		for _, then := range []string{"delete", "put"} {
			t.Run(ft[0]+"-"+ft[1]+"-"+then, func(t *testing.T) {
				h, store := newTestAPI(t)
				tok := getToken(t, h)
				if err := store.CreateBucket("b"); err != nil {
					t.Fatal(err)
				}
				if ft[0] != "" {
					if err := store.SetBucketVersioning("b", ft[0]); err != nil {
						t.Fatal(err)
					}
				}
				put := func(content string) (int, string) {
					var body bytes.Buffer
					mw := multipart.NewWriter(&body)
					fw, _ := mw.CreateFormFile("file", "k")
					_, _ = fw.Write([]byte(content))
					_ = mw.Close()
					req := httptest.NewRequest(http.MethodPost, "/api/v1/buckets/b/upload", &body)
					req.Header.Set("Content-Type", mw.FormDataContentType())
					req.Header.Set("Authorization", "Bearer "+tok)
					rr := httptest.NewRecorder()
					h.ServeHTTP(rr, req)
					return rr.Code, rr.Body.String()
				}
				if code, _ := put("old data"); code >= 300 {
					t.Fatalf("setup upload: %d", code)
				}
				plain := h.engine
				engine := &pausingEngine{Engine: plain, key: "k", before: true, stored: make(chan struct{}), proceed: make(chan struct{})}
				h.engine = engine
				type answer struct {
					code int
					body string
				}
				first := make(chan answer, 1)
				go func() { c, b := put("first upload"); first <- answer{c, b} }()
				select {
				case <-engine.stored:
				case <-time.After(20 * time.Second):
					t.Fatal("the upload never began")
				}
				if err := store.SetBucketVersioning("b", ft[1]); err != nil {
					t.Fatal(err)
				}
				if then == "delete" {
					if err := h.consoleDeleteObject("b", "k"); err != nil {
						t.Fatalf("delete: %v", err)
					}
				} else if code, body := put("second upload"); code >= 300 {
					t.Fatalf("second upload: %d %s", code, body)
				}
				close(engine.proceed)
				a := <-first
				t.Logf("first upload: %d %s", a.code, a.body)

				etag := func(s string) string { return fmt.Sprintf("%q", fmt.Sprintf("%x", md5.Sum([]byte(s)))) }
				read := func(version string) (string, bool) {
					var rc storage.ReadSeekCloser
					var err error
					if version == "" {
						rc, _, err = plain.GetObject("b", "k")
					} else {
						rc, _, err = plain.GetObjectVersion("b", "k", version)
					}
					if err != nil {
						return "", false
					}
					defer func() { _ = rc.Close() }()
					d, _ := io.ReadAll(rc)
					return string(d), true
				}
				p, perr := store.GetObjectMeta("b", "k")
				versions, _, err := store.ListObjectVersions("b", "k", "", "", 1000)
				if err != nil {
					t.Fatal(err)
				}
				latest := 0
				for _, v := range versions {
					if v.Key != "k" {
						continue
					}
					if v.IsLatest {
						latest++
						if perr != nil || p.VersionID != v.VersionID {
							t.Errorf("version %s says it is latest, the pointer names %q", v.VersionID, p.VersionID)
						}
					}
					if v.DeleteMarker {
						continue
					}
					data, ok := read(v.VersionID)
					if !ok && v.VersionID == "null" {
						data, ok = read("")
					}
					if !ok || etag(data) != v.ETag {
						t.Errorf("version %s (%s) has data %q (%v)", v.VersionID, v.ETag, data, ok)
					}
				}
				if perr == nil && p.VersionID == "" && !p.DeleteMarker {
					if data, ok := read(""); !ok || etag(data) != p.ETag {
						t.Errorf("the current object has data %q (%v), record %s", data, ok, p.ETag)
					}
				}
				if perr == nil && p.VersionID != "" && latest != 1 {
					t.Errorf("the pointer names %s, %d versions say they are latest", p.VersionID, latest)
				}
			})
		}
	}
}

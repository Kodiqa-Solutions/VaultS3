package s3

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/erasure"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// afterBodyEngine runs atEnd once the engine has read the last byte of an
// upload's body, before the engine goes on to code and store it.
type afterBodyEngine struct {
	storage.Engine
	atEnd func()
}

func (e *afterBodyEngine) PutObject(bucket, key string, r io.Reader, size int64) (int64, string, error) {
	if e.atEnd != nil {
		r = &endHook{r: r, fn: e.atEnd}
	}
	return e.Engine.PutObject(bucket, key, r, size)
}

type endHook struct {
	r    io.Reader
	fn   func()
	done bool
}

func (h *endHook) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if err == io.EOF && !h.done {
		h.done = true
		h.fn()
	}
	return n, err
}

// onRead runs fn on its first read and then ends, so a body can do something
// part way through.
type onRead struct {
	fn   func()
	done bool
}

func (o *onRead) Read([]byte) (int, error) {
	if !o.done {
		o.done = true
		o.fn()
	}
	return 0, io.EOF
}

const lockWindowBlock = 4096

func newErasureLockServer(t *testing.T) (*Handler, *metadata.Store, *afterBodyEngine, *httptest.Server) {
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
	ec, err := erasure.NewEngine(fs, erasure.Config{DataShards: 2, ParityShards: 1, BlockSize: lockWindowBlock})
	if err != nil {
		t.Fatal(err)
	}
	engine := &afterBodyEngine{Engine: ec}
	h := NewHandler(store, engine, NewAuthenticator(testAccessKey, testSecretKey, store, nil, nil), false, "", nil)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := engine.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	return h, store, engine, ts
}

// A legal hold set while an erasure coded upload of unknown length (chunked,
// or aws-chunked without a decoded length) is being written has to keep the
// object it lands on. Such an upload is read into memory up to one block, and a
// larger one is spilled to disk and coded from there, so the whole body is read
// well before the object is replaced. A review asked whether a hold arriving in
// between was lost. It is not: the check at the end of the body takes the key's
// commit lock (BodyCheck in writeObject) and keeps it until the record is
// written, and a legal hold or retention change waits for that lock.
func TestErasureUnknownLengthUploadKeepsALockSetMeanwhile(t *testing.T) {
	sizes := map[string]int{
		"small, stored whole":     lockWindowBlock / 2,
		"one block, spilled":      lockWindowBlock,
		"several blocks, spilled": 3*lockWindowBlock + 7,
	}
	for name, size := range sizes {
		t.Run(name, func(t *testing.T) {
			h, store, engine, ts := newErasureLockServer(t)
			old := bytes.Repeat([]byte("o"), 3*lockWindowBlock+1)
			newData := bytes.Repeat([]byte("n"), size)
			hold := func(key string) int {
				code, _, _ := status(t, http.MethodPut, ts.URL+"/b/"+key+"?legal-hold", "<LegalHold><Status>ON</Status></LegalHold>", nil)
				return code
			}
			putOld := func(key string) {
				t.Helper()
				if _, err := h.objects.writeObject(newObject{bucket: "b", key: key, body: bytes.NewReader(old), size: int64(len(old))}); err != nil {
					t.Fatal(err)
				}
			}
			get := func(key string) []byte {
				_, _, b := status(t, http.MethodGet, ts.URL+"/b/"+key, "", nil)
				return []byte(b)
			}

			// Set before the last byte: the check at the end refuses the upload.
			putOld("during")
			body := io.MultiReader(bytes.NewReader(newData[:size-1]), &onRead{fn: func() {
				if code := hold("during"); code != http.StatusOK {
					t.Errorf("hold during the upload: %d", code)
				}
			}}, bytes.NewReader(newData[size-1:]))
			_, err := h.objects.writeObject(newObject{bucket: "b", key: "during", body: body, size: -1})
			var re *reqError
			if !errors.As(err, &re) || re.code != "AccessDenied" {
				t.Errorf("upload over an object held during it: %v, want AccessDenied", err)
			}
			if got := get("during"); !bytes.Equal(got, old) {
				t.Errorf("the held object was replaced (%d bytes)", len(got))
			}

			// Sent after the last byte, while the engine codes and stores the
			// object: the hold waits for the write and then lands on the new
			// object. Had it been answered first, the upload would have replaced
			// a held object.
			putOld("after")
			answered := make(chan int, 1)
			heldFirst := false
			engine.atEnd = func() {
				go func() { answered <- hold("after") }()
				select {
				case code := <-answered:
					heldFirst = true
					answered <- code
				case <-time.After(300 * time.Millisecond):
				}
			}
			_, err = h.objects.writeObject(newObject{bucket: "b", key: "after", body: io.MultiReader(bytes.NewReader(newData)), size: -1})
			engine.atEnd = nil
			code := <-answered
			if heldFirst && err == nil {
				t.Errorf("the hold was answered (%d) before the upload ended, and the upload still replaced the object", code)
			}
			if err != nil || code != http.StatusOK {
				t.Fatalf("upload: %v, hold: %d", err, code)
			}
			if got := get("after"); !bytes.Equal(got, newData) {
				t.Errorf("after the upload: %d bytes, want the new %d", len(got), len(newData))
			}
			if m, err := store.GetObjectMeta("b", "after"); err != nil || !m.LegalHold || m.Size != int64(size) {
				t.Errorf("the hold did not land on the new object: %+v %v", m, err)
			}
		})
	}
}

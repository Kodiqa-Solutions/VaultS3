package scanner

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage/placementtest"
)

func newScanRig(t *testing.T, webhookURL string, failClosed bool) (*Scanner, storage.Engine) {
	t.Helper()
	base := t.TempDir()
	eng, err := storage.NewFileSystem(filepath.Join(base, "data"))
	if err != nil {
		t.Fatalf("fs: %v", err)
	}
	store, err := metadata.NewStore(filepath.Join(base, "meta.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	eng.CreateBucketDir("b")
	store.CreateBucket("b")

	s := NewScanner(store, eng, webhookURL, 1, 5, "quarantine", failClosed, 100*1024*1024, 16)
	return s, eng
}

func TestScannerCleanObjectStays(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	}))
	defer srv.Close()

	s, eng := newScanRig(t, srv.URL, false)
	putRec(t, s, eng, "good.txt", "safe content")

	s.processJob(ScanJob{Bucket: "b", Key: "good.txt", Size: 12})

	res := s.RecentResults(10)
	if len(res) != 1 || res[0].Status != "clean" {
		t.Fatalf("results=%+v, want one clean", res)
	}
	if !eng.ObjectExists("b", "good.txt") {
		t.Fatal("clean object should remain in place")
	}
}

func TestScannerInfectedObjectQuarantined(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotAcceptable) // 406 == infected
		w.Write([]byte("EICAR-Test-Signature found"))
	}))
	defer srv.Close()

	s, eng := newScanRig(t, srv.URL, false)
	putRec(t, s, eng, "evil.txt", "virus")

	s.processJob(ScanJob{Bucket: "b", Key: "evil.txt", Size: 5})

	res := s.RecentResults(10)
	if len(res) != 1 || res[0].Status != "infected" {
		t.Fatalf("results=%+v, want one infected", res)
	}
	if eng.ObjectExists("b", "evil.txt") {
		t.Fatal("infected object should be removed from its bucket")
	}
	if !eng.ObjectExists("quarantine", "b/evil.txt") {
		t.Fatal("infected object should be moved to the quarantine bucket")
	}
}

func TestScannerFailClosedQuarantinesOnWebhookError(t *testing.T) {
	// Unreachable webhook (connection refused).
	s, eng := newScanRig(t, "http://127.0.0.1:1/scan", true)
	putRec(t, s, eng, "x.txt", "data")

	s.processJob(ScanJob{Bucket: "b", Key: "x.txt", Size: 4})

	res := s.RecentResults(10)
	if len(res) != 1 || res[0].Status != "error" {
		t.Fatalf("results=%+v, want one error", res)
	}
	if eng.ObjectExists("b", "x.txt") {
		t.Fatal("fail-closed mode must quarantine on webhook error")
	}
	if !eng.ObjectExists("quarantine", "b/x.txt") {
		t.Fatal("object should be in quarantine after fail-closed error")
	}
}

func TestScannerQueueDepth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s, _ := newScanRig(t, srv.URL, false)
	if s.QueueDepth() != 0 {
		t.Fatalf("queue should start empty, got %d", s.QueueDepth())
	}
	s.Scan(ScanJob{Bucket: "b", Key: "k", Size: 10})
	if s.QueueDepth() != 1 {
		t.Fatalf("queue depth=%d, want 1 after enqueue", s.QueueDepth())
	}

	// Objects larger than maxScanSize are skipped, not enqueued.
	big, _ := newScanRig(t, srv.URL, false)
	big.maxScanSize = 5
	big.Scan(ScanJob{Bucket: "b", Key: "huge", Size: 1000})
	if big.QueueDepth() != 0 {
		t.Fatalf("oversized object should be skipped, queue=%d", big.QueueDepth())
	}
}

// Quarantine moved an object out of its bucket past its object lock.
func TestScannerKeepsALockedObject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotAcceptable)
	}))
	defer srv.Close()
	s, eng := newScanRig(t, srv.URL, true)
	for key, until := range map[string]int64{"held": time.Now().Unix() + 3600, "expired": time.Now().Unix() - 3600} {
		if _, _, err := eng.PutObject("b", key, strings.NewReader("virus"), 5); err != nil {
			t.Fatal(err)
		}
		if err := s.store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: key, Size: 5, RetentionMode: "COMPLIANCE", RetentionUntil: until}); err != nil {
			t.Fatal(err)
		}
		s.processJob(ScanJob{Bucket: "b", Key: key, Size: 5})
		if !eng.ObjectExists("quarantine", "b/"+key) {
			t.Errorf("%s: no copy in quarantine", key)
		}
	}
	if _, err := s.store.GetObjectMeta("b", "held"); err != nil || !eng.ObjectExists("b", "held") {
		t.Errorf("the locked object was removed (%v)", err)
	}
	if eng.ObjectExists("b", "expired") {
		t.Error("an object whose retention has ended was kept")
	}
}

// leaderlessStore has no answer for a while.
type leaderlessStore struct {
	metadata.StoreAPI
	misses int
}

func (s *leaderlessStore) GetObjectMetaConsistent(b, k string) (*metadata.ObjectMeta, error) {
	if s.misses--; s.misses >= 0 {
		return nil, metadata.ErrShardUnavailable
	}
	return s.StoreAPI.GetObjectMetaConsistent(b, k)
}

func TestScannerRemovesAnInfectedObjectOnceItsLockCanBeRead(t *testing.T) {
	defer func(n int, d time.Duration) { lockReadTries, lockReadPause = n, d }(lockReadTries, lockReadPause)
	lockReadTries, lockReadPause = 5, time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotAcceptable)
	}))
	defer srv.Close()
	for misses, kept := range map[int]bool{3: false, 99: true} {
		s, eng := newScanRig(t, srv.URL, true)
		putRec(t, s, eng, "evil", "virus")
		s.store = &leaderlessStore{s.store, misses}
		s.processJob(ScanJob{Bucket: "b", Key: "evil", Size: 5})
		if eng.ObjectExists("b", "evil") != kept {
			t.Errorf("no answer %d times: kept %v, want %v", misses, !kept, kept)
		}
	}
}

// putRec stores an object with its record, as every upload does.
func putRec(t *testing.T, s *Scanner, eng storage.Engine, key, data string) metadata.ObjectMeta {
	t.Helper()
	n, etag, err := eng.PutObject("b", key, strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	m := metadata.ObjectMeta{Bucket: "b", Key: key, Size: n, ETag: etag, ContentType: "text/x", LastModified: 1}
	if err := s.store.PutObjectMeta(m); err != nil {
		t.Fatal(err)
	}
	return m
}

// replacingStore has a client replace the object once it was copied to
// quarantine.
type replacingStore struct {
	metadata.StoreAPI
	replace func()
}

func (s *replacingStore) PutObjectMeta(m metadata.ObjectMeta) error {
	err := s.StoreAPI.PutObjectMeta(m)
	if m.Bucket == "quarantine" && s.replace != nil {
		f := s.replace
		s.replace = nil
		f()
	}
	return err
}

func infectedServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotAcceptable)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The scanner removed whatever was at the key: a clean object a client had put
// there since, among others.
func TestScannerKeepsTheObjectThatReplacedTheInfectedOne(t *testing.T) {
	s, eng := newScanRig(t, infectedServer(t), false)
	m := putRec(t, s, eng, "k", "virus")
	raw := s.store
	s.store = &replacingStore{raw, func() {
		_, etag, err := eng.PutObject("b", "k", strings.NewReader("clean one"), 9)
		if err != nil {
			t.Error(err)
		}
		if err := raw.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", Size: 9, ETag: etag, LastModified: 2}); err != nil {
			t.Error(err)
		}
	}}
	s.processJob(ScanJob{Bucket: "b", Key: "k", Size: 5, ETag: m.ETag})
	if n, err := eng.ObjectSize("b", "k"); err != nil || n != 9 {
		t.Errorf("the clean object is gone (%d bytes, %v)", n, err)
	}
	if cur, err := raw.GetObjectMeta("b", "k"); err != nil || cur.Size != 9 {
		t.Errorf("its record is gone: %v", err)
	}
	// What was quarantined can be read like any object.
	if q, err := raw.GetObjectMeta("quarantine", "b/k"); err != nil || q.ETag != m.ETag || q.ContentType != "text/x" {
		t.Errorf("quarantine record: %+v %v", q, err)
	}
}

// In a bucket with versioning each version is scanned, kept apart in quarantine,
// and removed by itself. The plain file, an older and here locked object, was
// what got read and removed.
func TestScannerQuarantinesExactlyTheScannedVersion(t *testing.T) {
	s, eng := newScanRig(t, infectedServer(t), false)
	putRec(t, s, eng, "k", "old and locked")
	null := metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: "null", Size: 14, LegalHold: true, LastModified: 1}
	if err := s.store.PutObjectVersion(null); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, data := range []string{"version one", "version two"} {
		id := metadata.NewVersionID("")
		n, etag, err := eng.PutObjectVersion("b", "k", id, strings.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		m := metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: id, Size: n, ETag: etag, IsLatest: true, LastModified: int64(10 + i)}
		if err := s.store.PutObjectVersion(m); err != nil {
			t.Fatal(err)
		}
		if err := s.store.PutObjectMeta(m); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		s.Scan(ScanJob{Bucket: "b", Key: "k", Size: n, VersionID: id, ETag: etag})
	}
	for range ids {
		s.processJob(<-s.jobs)
	}
	for i, id := range ids {
		if n, err := eng.ObjectSize("quarantine", "b/k."+id); err != nil || n != 11 {
			t.Errorf("version %d in quarantine: %d bytes, %v", i+1, n, err)
		}
		if _, err := s.store.GetObjectVersion("b", "k", id); err == nil {
			t.Errorf("version %d is still there", i+1)
		}
	}
	if !eng.ObjectExists("b", "k") {
		t.Error("the locked object from before versioning is gone")
	}
	if cur, err := s.store.GetObjectMeta("b", "k"); err != nil || cur.VersionID != "null" {
		t.Errorf("current version after both went: %+v %v", cur, err)
	}
}

// "a" in quarantine stood in the way of "a/x", which then stayed where it was.
func TestScannerQuarantinesKeysThatNest(t *testing.T) {
	s, eng := newScanRig(t, infectedServer(t), false)
	for _, k := range []string{"a", "p/q"} {
		putRec(t, s, eng, k, "virus")
		s.processJob(ScanJob{Bucket: "b", Key: k, Size: 5})
	}
	for _, k := range []string{"a/x", "p"} {
		putRec(t, s, eng, k, "virus")
		s.processJob(ScanJob{Bucket: "b", Key: k, Size: 5})
		if eng.ObjectExists("b", k) {
			t.Errorf("%s stayed in its bucket", k)
		}
	}
	list, _, err := s.store.ListLatestObjects("quarantine", "", "", 10)
	if err != nil || len(list) != 4 {
		t.Fatalf("%d objects in quarantine, want 4 (%v)", len(list), err)
	}
	for _, q := range list {
		if n, err := eng.ObjectSize("quarantine", q.Key); err != nil || n != 5 {
			t.Errorf("%s: %d bytes, %v", q.Key, n, err)
		}
	}
}

// On a cluster a quarantined object was on one node only until the repair ran.
func TestQuarantinedObjectIsCopiedToTheOtherNodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotAcceptable) }))
	defer srv.Close()
	s, eng := newScanRig(t, srv.URL, false)
	placement, sent := placementtest.Watch(t, s.store)
	s.SetPlacement(placement)
	putRec(t, s, eng, "evil.txt", "virus")
	s.processJob(ScanJob{Bucket: "b", Key: "evil.txt", Size: 5})
	if got := sent(); len(got) != 1 || got[0] != "quarantine/b/evil.txt@" {
		t.Errorf("sent %v", got)
	}
}

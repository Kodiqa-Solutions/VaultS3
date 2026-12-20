package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// TestClusterReplicaPutHandler covers issue #37 replica fan-out: the inter-node
// replica-put endpoint stores object data on the local engine (cluster-secret
// authed) and rejects an unauthenticated caller.
func TestClusterReplicaPutHandler(t *testing.T) {
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	handler := h.ClusterReplicaPutHandler("s3cr3t")

	// Missing secret → 401, nothing stored.
	rr := httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodPost, "/cluster/replica-put?bucket=b&key=k", strings.NewReader("replica-bytes")))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no secret: status %d, want 401", rr.Code)
	}
	if h.engine.ObjectExists("b", "k") {
		t.Fatal("object stored without authentication")
	}

	// Correct secret → 200, object on the local engine.
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/cluster/replica-put?bucket=b&key=k", strings.NewReader("replica-bytes"))
	req.Header.Set(clusterSecretHeader, "s3cr3t")
	handler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("with secret: status %d, want 200", rr.Code)
	}
	if !h.engine.ObjectExists("b", "k") {
		t.Fatal("replica object not stored on the local engine")
	}
}

// TestClusterObjectDeleteHandler covers issue #34 layer 2: the inter-node
// object-delete endpoint removes the local engine file (cluster-secret authed)
// and rejects an unauthenticated caller.
func TestClusterObjectDeleteHandler(t *testing.T) {
	fastReaps(t)
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	if _, _, err := h.engine.PutObject("b", "k", strings.NewReader("data"), 4); err != nil {
		t.Fatalf("seed object: %v", err)
	}
	if !h.engine.ObjectExists("b", "k") {
		t.Fatal("precondition: object should exist")
	}
	handler := h.ClusterObjectDeleteHandler("s3cr3t")

	// Wrong/missing secret → 401, file untouched.
	rr := httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodPost, "/cluster/object-delete?bucket=b&key=k", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no secret: status %d, want 401", rr.Code)
	}
	if !h.engine.ObjectExists("b", "k") {
		t.Fatal("file removed without authentication")
	}

	// Correct secret → 200, file reaped.
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/cluster/object-delete?bucket=b&key=k", nil)
	req.Header.Set(clusterSecretHeader, "s3cr3t")
	handler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("with secret: status %d, want 200", rr.Code)
	}
	if h.engine.ObjectExists("b", "k") {
		t.Fatal("object file was not reaped")
	}
}

// fakeCluster is a test ClusterController.
type fakeCluster struct {
	self, leader     string
	isLeader         bool
	members          []ClusterMember
	joined, left     []string
	joinErr, leaveEr error
	shardMap         *ShardAssignment
	localShards      []LocalShard
}

func (f *fakeCluster) SelfID() string             { return f.self }
func (f *fakeCluster) IsLeader() bool             { return f.isLeader }
func (f *fakeCluster) LeaderID() string           { return f.leader }
func (f *fakeCluster) Members() []ClusterMember   { return f.members }
func (f *fakeCluster) ShardMap() *ShardAssignment { return f.shardMap }
func (f *fakeCluster) LocalShards() []LocalShard  { return f.localShards }
func (f *fakeCluster) Join(id, addr string) error {
	f.joined = append(f.joined, id)
	return f.joinErr
}
func (f *fakeCluster) Leave(id string) error {
	f.left = append(f.left, id)
	return f.leaveEr
}

func TestClusterStatusNotClustered(t *testing.T) {
	h, _ := newTestAPI(t)
	rr := httptest.NewRecorder()
	h.handleClusterStatus(rr, httptest.NewRequest(http.MethodGet, "/x", nil))
	var out map[string]any
	json.Unmarshal(rr.Body.Bytes(), &out)
	if out["clustered"] != false {
		t.Fatalf("want clustered=false, got %v", out["clustered"])
	}
}

func TestClusterStatusAndMembership(t *testing.T) {
	h, _ := newTestAPI(t)
	fc := &fakeCluster{
		self: "node-0", leader: "node-0", isLeader: true,
		members: []ClusterMember{
			{NodeID: "node-0", Address: "10.0.0.1:7000", Suffrage: "Voter", Leader: true},
			{NodeID: "node-1", Address: "10.0.0.2:7000", Suffrage: "Voter"},
		},
	}
	writable := &atomic.Bool{}
	writable.Store(true)
	h.SetWritable(writable)
	rebalanced := false
	h.SetClusterController(fc, func() { rebalanced = true }, func() bool { return false })
	tok := getToken(t, h)

	// status (via full ServeHTTP so auth + routing are exercised)
	rr := doRequest(h, "GET", "/cluster/status", nil, tok)
	var st struct {
		Clustered bool            `json:"clustered"`
		Members   []ClusterMember `json:"members"`
		Writable  bool            `json:"writable"`
	}
	json.Unmarshal(rr.Body.Bytes(), &st)
	if !st.Clustered || len(st.Members) != 2 || !st.Writable {
		t.Fatalf("unexpected status: %+v (%s)", st, rr.Body.String())
	}

	// join
	if rr := doRequest(h, "POST", "/cluster/join", map[string]string{"nodeId": "node-2", "addr": "10.0.0.3:7000"}, tok); rr.Code != http.StatusOK {
		t.Fatalf("join: %d %s", rr.Code, rr.Body.String())
	}
	if len(fc.joined) != 1 || fc.joined[0] != "node-2" {
		t.Fatalf("join not recorded: %v", fc.joined)
	}

	// join missing fields → 400
	if rr := doRequest(h, "POST", "/cluster/join", map[string]string{"nodeId": "x"}, tok); rr.Code != http.StatusBadRequest {
		t.Fatalf("join missing addr: want 400, got %d", rr.Code)
	}

	// leave
	if rr := doRequest(h, "POST", "/cluster/leave", map[string]string{"nodeId": "node-1"}, tok); rr.Code != http.StatusOK {
		t.Fatalf("leave: %d %s", rr.Code, rr.Body.String())
	}
	if len(fc.left) != 1 || fc.left[0] != "node-1" {
		t.Fatalf("leave not recorded: %v", fc.left)
	}

	// drain self (empty body defaults to this node) → flag flips false
	if rr := doRequest(h, "POST", "/cluster/drain", nil, tok); rr.Code != http.StatusOK {
		t.Fatalf("drain: %d %s", rr.Code, rr.Body.String())
	}
	if writable.Load() {
		t.Fatal("drain did not clear the writable flag")
	}
	// undrain → flag back to true
	if rr := doRequest(h, "POST", "/cluster/undrain", nil, tok); rr.Code != http.StatusOK {
		t.Fatalf("undrain: %d %s", rr.Code, rr.Body.String())
	}
	if !writable.Load() {
		t.Fatal("undrain did not set the writable flag")
	}

	// Rebalance is retired: it says so and points at repair, and moves nothing.
	if rr := doRequest(h, "POST", "/cluster/rebalance", nil, tok); rr.Code != http.StatusOK ||
		!strings.Contains(rr.Body.String(), "retired") || !strings.Contains(rr.Body.String(), "repair") {
		t.Fatalf("rebalance: %d %s", rr.Code, rr.Body.String())
	}
	if rebalanced {
		t.Fatal("the retired rebalance still triggered data movement")
	}
}

// Regression (5.0.11 round 14): the inter-node delete removed the file of
// whatever key it was given, so deleting a legacy record "./doc" on one node
// destroyed doc's data on every node. Such a key's data is never deleted.
func TestClusterObjectDeleteKeepsTheFileOfAnAliasingKey(t *testing.T) {
	h, store := newTestAPI(t)
	store.CreateBucket("b")
	h.engine.PutObject("b", "doc", strings.NewReader("data"), 4)
	handler := h.ClusterObjectDeleteHandler("s3cr3t")
	req := httptest.NewRequest(http.MethodPost, "/cluster/object-delete?bucket=b&key=.%2Fdoc", nil)
	req.Header.Set(clusterSecretHeader, "s3cr3t")
	handler(httptest.NewRecorder(), req)
	if !h.engine.ObjectExists("b", "doc") {
		t.Fatal("an inter-node delete of ./doc destroyed doc's data")
	}
}

// A delete sent by another node arrives after its client was answered, and may
// find the key written again here: that object's data stays. Seen on a cluster
// as an acknowledged write that listed and could not be read on any node.
func TestLateClusterDeleteKeepsANewerObject(t *testing.T) {
	fastReaps(t)
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	one := func(key, version string) {
		req := httptest.NewRequest(http.MethodPost, "/cluster/object-delete?bucket=b&key="+key+"&version="+version, nil)
		req.Header.Set(clusterSecretHeader, "s")
		h.ClusterObjectDeleteHandler("s")(httptest.NewRecorder(), req)
	}
	batch := func(key, _ string) {
		req := httptest.NewRequest(http.MethodPost, "/cluster/object-delete-batch", strings.NewReader(`{"bucket":"b","keys":["`+key+`","other"]}`))
		req.Header.Set(clusterSecretHeader, "s")
		h.ClusterObjectDeleteBatchHandler("s")(httptest.NewRecorder(), req)
	}
	for name, reap := range map[string]func(key, version string){"single": one, "batch": batch} {
		put := func(record bool) {
			t.Helper()
			_, etag, err := h.engine.PutObject("b", "k", strings.NewReader("new"), 3)
			if err != nil {
				t.Fatal(err)
			}
			if record {
				if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", ETag: etag, Size: 3}); err != nil {
					t.Fatal(err)
				}
			}
		}
		put(true)
		reap("k", "")
		if !h.engine.ObjectExists("b", "k") {
			t.Errorf("%s: a late delete took the data of an object written since", name)
		}
		// Still the deleted object's: no record any more, or a delete marker.
		if err := store.DeleteObjectMeta("b", "k"); err != nil {
			t.Fatal(err)
		}
		reap("k", "")
		if h.engine.ObjectExists("b", "k") {
			t.Errorf("%s: the deleted object's data was kept", name)
		}

		// A client write under way: the delete waits for its record.
		put(false)
		unlock := storage.LockObjectKeyShared("b", "k")
		reap("k", "") // returns at once
		time.Sleep(50 * time.Millisecond)
		put(true)
		unlock()
		waitReapsIdle(t, h)
		if !h.engine.ObjectExists("b", "k") {
			t.Errorf("%s: a delete that waited for a write took its data", name)
		}
		if err := store.DeleteObjectMeta("b", "k"); err != nil {
			t.Fatal(err)
		}
	}

	// The null version of a bucket with versioning suspended is replaced in
	// place, so it has the same window.
	if _, _, err := h.engine.PutObjectVersion("b", "v", "null", strings.NewReader("new"), 3); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectVersion(metadata.ObjectMeta{Bucket: "b", Key: "v", VersionID: "null", ETag: "e", Size: 3}); err != nil {
		t.Fatal(err)
	}
	has := func() bool {
		rc, _, err := h.engine.GetObjectVersion("b", "v", "null")
		if err == nil {
			_ = rc.Close()
		}
		return err == nil
	}
	one("v", "null")
	if !has() {
		t.Error("a late delete took the data of a null version written since")
	}
	if err := store.PutObjectVersion(metadata.ObjectMeta{Bucket: "b", Key: "v", VersionID: "null", DeleteMarker: true}); err != nil {
		t.Fatal(err)
	}
	one("v", "null")
	if has() {
		t.Error("the data of a null version behind a delete marker was kept")
	}
}

// unsureStore fails its consistent reads until it is told not to.
type unsureStore struct {
	metadata.StoreAPI
	fail func() error // nil error: answer
}

func (s unsureStore) GetObjectMetaConsistent(b, k string) (*metadata.ObjectMeta, error) {
	if err := s.fail(); err != nil {
		return nil, err
	}
	return s.StoreAPI.GetObjectMetaConsistent(b, k)
}

// A node that cannot read the record, for whatever reason, keeps the file and
// looks again later.
func TestClusterDeleteWaitsUntilItCanCheck(t *testing.T) {
	fastReaps(t)
	for name, fail := range map[string]func() error{
		"cut off":       func() error { return metadata.ErrShardUnavailable },
		"store closing": func() error { return errors.New("database not open") },
		"panic":         func() error { panic("nil bucket") },
	} {
		t.Run(name, func(t *testing.T) {
			h, store := newTestAPI(t)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"gone", "again"} {
				if _, _, err := h.engine.PutObject("b", k, strings.NewReader("data"), 4); err != nil {
					t.Fatal(err)
				}
			}
			var ok atomic.Bool
			h.store = unsureStore{h.store, func() error {
				if ok.Load() {
					return nil
				}
				return fail()
			}}
			h.reapLocalCopy("b", "gone", "")
			h.reapLocalCopy("b", "again", "")
			time.Sleep(100 * time.Millisecond)
			if !h.engine.ObjectExists("b", "gone") || !h.engine.ObjectExists("b", "again") {
				t.Fatal("removed data without knowing whose it was")
			}
			if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "again", ETag: "e", Size: 4}); err != nil {
				t.Fatal(err)
			}
			ok.Store(true)
			waitReapsIdle(t, h)
			if h.engine.ObjectExists("b", "gone") {
				t.Error("the deleted object's data was left behind")
			}
			if !h.engine.ObjectExists("b", "again") {
				t.Error("the data of an object written since was removed")
			}
		})
	}
}

func fastReaps(t *testing.T) {
	d := reapRetryDelay
	reapRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { reapRetryDelay = d })
}

// reapingStore lets a delete from another node arrive just before each record of
// an object or version is written, when its file is already there.
type reapingStore struct {
	metadata.StoreAPI
	reap func(key, version string)
}

func (s reapingStore) PutObjectMeta(m metadata.ObjectMeta) error {
	s.reap(m.Key, m.VersionID)
	return s.StoreAPI.PutObjectMeta(m)
}

func (s reapingStore) PutObjectVersion(m metadata.ObjectMeta) error {
	s.reap(m.Key, m.VersionID)
	return s.StoreAPI.PutObjectVersion(m)
}

// A dashboard upload holds the key's lock from its file to its record.
func TestClusterDeleteSparesADashboardUpload(t *testing.T) {
	for _, versioning := range []string{"", "Suspended", "Enabled"} {
		t.Run("versioning "+versioning, func(t *testing.T) {
			fastReaps(t)
			h, store := newTestAPI(t)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			if versioning != "" {
				if err := store.SetBucketVersioning("b", versioning); err != nil {
					t.Fatal(err)
				}
			}
			tok := getToken(t, h)
			reaps := 0
			h.store = reapingStore{h.store, func(k, v string) { reaps++; h.reapLocalCopy("b", k, v) }}
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, err := mw.CreateFormFile("file", "k.txt")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte("uploaded"))
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/buckets/b/upload", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rr := httptest.NewRecorder()
			req.Header.Set("Authorization", "Bearer "+tok)
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK || reaps == 0 {
				t.Fatalf("upload: %d %s, %d deletes arrived", rr.Code, rr.Body, reaps)
			}
			waitReapsIdle(t, h)
			meta, err := store.GetObjectMeta("b", "k.txt")
			if err != nil {
				t.Fatal(err)
			}
			rc, _, err := h.openLocalCopy("b", "k.txt", meta.VersionID)
			if err != nil {
				t.Fatalf("the upload was answered, and its data is gone: %v", err)
			}
			_ = rc.Close()
		})
	}
}

// Neither a copy record that names another object nor a version ID is proof
// that a file is unused.
func TestClusterDeleteKeepsWhatARecordOwns(t *testing.T) {
	fastReaps(t)
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	idx, err := metadata.OpenCopyIndex(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	h.copies = idx
	if _, _, err := h.engine.PutObject("b", "k", strings.NewReader("data"), 4); err != nil {
		t.Fatal(err)
	}
	idx.Record("b", "k", "", "other", 4)
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", ETag: "mine", Size: 4}); err != nil {
		t.Fatal(err)
	}
	h.reapLocalCopy("b", "k", "")
	if !h.engine.ObjectExists("b", "k") {
		t.Error("removed the current object's data on the word of the copy record")
	}

	// A version that replication stored again, behind a newer one.
	if _, _, err := h.engine.PutObjectVersion("b", "v", "v1", strings.NewReader("data"), 4); err != nil {
		t.Fatal(err)
	}
	for _, m := range []metadata.ObjectMeta{{VersionID: "v1", ETag: "e", Size: 4}, {VersionID: "v2", IsLatest: true}} {
		m.Bucket, m.Key = "b", "v"
		if err := store.PutObjectVersion(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "v", VersionID: "v2"}); err != nil {
		t.Fatal(err)
	}
	has := func() bool {
		rc, _, err := h.engine.GetObjectVersion("b", "v", "v1")
		if err == nil {
			_ = rc.Close()
		}
		return err == nil
	}
	h.reapLocalCopy("b", "v", "v1")
	if !has() {
		t.Error("removed the data of a version that was stored again")
	}
	if err := store.DeleteObjectVersion("b", "v", "v1"); err != nil {
		t.Fatal(err)
	}
	h.reapLocalCopy("b", "v", "v1")
	if has() {
		t.Error("kept the data of a deleted version")
	}
}

func waitReapsIdle(t *testing.T, h *APIHandler) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		h.reaps.mu.Lock()
		running := h.reaps.running
		h.reaps.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the waiting deletes were never finished")
		}
	}
}

// An object written before versioning was enabled becomes the null version with
// its data still in the plain file. A late delete of the plain file spares it,
// but not a plain file the null version no longer uses.
func TestLateClusterDeleteKeepsAPreVersioningObject(t *testing.T) {
	for _, recorded := range []string{"", "e", "replaced"} { // the plain file's copy record
		t.Run("recorded "+recorded, func(t *testing.T) {
			fastReaps(t)
			h, store := newTestAPI(t)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			idx, err := metadata.OpenCopyIndex(filepath.Join(t.TempDir(), "c.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = idx.Close() }()
			h.copies = idx
			if _, _, err := h.engine.PutObject("b", "k", strings.NewReader("data"), 4); err != nil {
				t.Fatal(err)
			}
			if recorded != "" {
				idx.Record("b", "k", "", recorded, 4)
			}
			for _, m := range []metadata.ObjectMeta{{VersionID: "null", ETag: "e", Size: 4}, {VersionID: "v2", IsLatest: true}} {
				m.Bucket, m.Key = "b", "k"
				if err := store.PutObjectVersion(m); err != nil {
					t.Fatal(err)
				}
				if err := store.PutObjectMeta(m); err != nil {
					t.Fatal(err)
				}
			}
			h.reapLocalCopy("b", "k", "")
			time.Sleep(50 * time.Millisecond)
			// Another object's file would be served as the null version.
			if want := recorded != "replaced"; h.engine.ObjectExists("b", "k") != want {
				t.Fatalf("plain file kept: %v, want %v", !want, want)
			}
			// The null version's own file arrives: the plain one is of no use.
			if _, _, err := h.engine.PutObjectVersion("b", "k", "null", strings.NewReader("data"), 4); err != nil {
				t.Fatal(err)
			}
			h.reapLocalCopy("b", "k", "")
			waitReapsIdle(t, h)
			if h.engine.ObjectExists("b", "k") {
				t.Fatal("kept a plain file nothing refers to")
			}
		})
	}
}

// One bucket that cannot be read and one key being uploaded do not hold up the
// other waiting deletes.
func TestWaitingClusterDeletesDoNotBlockEachOther(t *testing.T) {
	fastReaps(t)
	h, store := newTestAPI(t)
	for _, b := range []string{"down", "up"} {
		if err := store.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
	}
	var ready, allReady atomic.Bool
	var asked atomic.Int64
	h.store = bucketStore{h.store, func(b string) error {
		if !allReady.Load() && (b == "down" || !ready.Load()) {
			asked.Add(1)
			return metadata.ErrShardUnavailable
		}
		return nil
	}}
	uploaded := storage.LockObjectKeyShared("up", "uploading")
	defer func() { // the queue ends before the test does
		uploaded()
		allReady.Store(true)
		waitReapsIdle(t, h)
	}()
	for i := 0; i < 50; i++ {
		h.reapLocalCopy("down", fmt.Sprintf("k%d", i), "")
	}
	h.reapLocalCopy("up", "uploading", "")
	if _, _, err := h.engine.PutObject("up", "k", strings.NewReader("data"), 4); err != nil {
		t.Fatal(err)
	}
	h.reapLocalCopy("up", "k", "")
	ready.Store(true)
	before := asked.Load()
	for end := time.Now().Add(5 * time.Second); h.engine.ObjectExists("up", "k"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a delete that could be judged was held up by others")
		}
	}
	if n := asked.Load() - before; n > 20 {
		t.Errorf("the unreadable bucket was asked %d times", n)
	}
}

type bucketStore struct {
	metadata.StoreAPI
	fail func(bucket string) error
}

func (s bucketStore) GetObjectMetaConsistent(b, k string) (*metadata.ObjectMeta, error) {
	if err := s.fail(b); err != nil {
		return nil, err
	}
	return s.StoreAPI.GetObjectMetaConsistent(b, k)
}

// A folder has no file to keep content in. An upload of content under such a
// name was answered as stored, and lost.
func TestUploadRefusesContentUnderAFolderName(t *testing.T) {
	for _, versioning := range []string{"", "Suspended", "Enabled"} {
		for _, content := range []string{"", "content"} {
			h, store := newTestAPI(t)
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			if versioning != "" {
				if err := store.SetBucketVersioning("b", versioning); err != nil {
					t.Fatal(err)
				}
			}
			tok := getToken(t, h)
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, err := mw.CreateFormFile("file", "docs/")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte(content))
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/buckets/b/upload", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.Header.Set("Authorization", "Bearer "+tok)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			refuse := content != "" && versioning != "Enabled"
			_, merr := store.GetObjectMeta("b", "docs/")
			if (rr.Code != http.StatusOK) != refuse || (merr != nil) != refuse {
				t.Errorf("versioning %q, content %q: status %d, recorded: %v, want refused: %v", versioning, content, rr.Code, merr == nil, refuse)
			}
		}
	}
}

// With versioning enabled nothing is replaced, so neither an upload nor a delete
// waits for a lock to be read.
func TestVersionedConsoleWritesDoNotNeedTheLeader(t *testing.T) {
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: "v1", IsLatest: true}); err != nil {
		t.Fatal(err)
	}
	h.store = unsureStore{h.store, func() error { return metadata.ErrShardUnavailable }}
	if cur, reason, err := h.replacedByUpload("b", "k", "Enabled"); err != nil || reason != "" || cur == nil {
		t.Errorf("upload: %v %q %v", cur, reason, err)
	}
	if _, _, err := h.replacedByUpload("b", "k", ""); err == nil {
		t.Error("an upload that replaces went on without reading the lock")
	}
	if err := h.consoleDeleteObject("b", "k"); err != nil {
		t.Errorf("delete: %v", err)
	}
}

func TestDashboardUploadGetsTheDefaultRetentionAndLeavesNoLock(t *testing.T) {
	h, store := newTestAPI(t)
	tok := getToken(t, h)
	upload := func(bucket, name, content string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(content))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/buckets/"+bucket+"/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+tok)
		h.ServeHTTP(httptest.NewRecorder(), req)
		done := make(chan struct{})
		go func() { storage.LockCommit(bucket, name)(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the upload of %q left the key locked", bucket, name)
		}
	}
	for _, versioning := range []string{"", "Enabled"} {
		b := "worm" + strings.ToLower(versioning)
		if err := store.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
		if err := store.SetBucketDefaultRetention(b, "COMPLIANCE", 30); err != nil {
			t.Fatal(err)
		}
		if versioning != "" {
			if err := store.SetBucketVersioning(b, versioning); err != nil {
				t.Fatal(err)
			}
		}
		upload(b, "doc", "content")
		if m, err := store.GetObjectMeta(b, "doc"); err != nil || !metadata.Locked(m) {
			t.Errorf("%s: no retention on an uploaded file: %+v %v", b, m, err)
		}
		upload(b, "x/", "1")
		upload(b, "x/", "")
	}
}

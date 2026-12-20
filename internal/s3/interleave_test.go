package s3

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

func status(t *testing.T, method, url, body string, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	resp := doSignedWithHeaders(t, method, url, []byte(body), headers)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// Deleting the newest version, or a delete marker, brought back the oldest
// content when the key had an object from before versioning.
func TestDeletingTheNewestVersionBringsBackTheOneBefore(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	url := ts.URL + "/b/k"
	put := func(data string) string {
		t.Helper()
		code, h, _ := status(t, http.MethodPut, url, data, nil)
		if code != http.StatusOK {
			t.Fatalf("put: %d", code)
		}
		time.Sleep(1100 * time.Millisecond) // the object from before versioning has only a second
		return h.Get("X-Amz-Version-Id")
	}
	get := func() string { _, _, b := status(t, http.MethodGet, url, "", nil); return b }
	put("before versioning")
	if err := store.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	v1, v2 := put("v1"), put("v2")
	if code, _, _ := status(t, http.MethodDelete, url+"?versionId="+v2, "", nil); code != http.StatusNoContent {
		t.Fatalf("delete v2: %d", code)
	}
	if got := get(); got != "v1" {
		t.Errorf("after deleting v2: %q, want v1", got)
	}
	_, h, _ := status(t, http.MethodDelete, url, "", nil)
	if code, _, _ := status(t, http.MethodDelete, url+"?versionId="+h.Get("X-Amz-Version-Id"), "", nil); code != http.StatusNoContent {
		t.Fatalf("delete the marker: %d", code)
	}
	if got := get(); got != "v1" {
		t.Errorf("after undeleting: %q, want v1", got)
	}
	// Listings mark that one, and a change of another version's tags leaves the
	// key where it is.
	vs, _, err := store.ListObjectVersions("b", "k", "", "", 10)
	metadata.MarkCurrent(store, vs)
	latest := ""
	for _, v := range vs {
		if v.IsLatest {
			latest += v.VersionID + " "
		}
	}
	if err != nil || latest != v1+" " {
		t.Errorf("marked latest: %q, want %q (%v)", latest, v1, err)
	}
	if code, _, b := status(t, http.MethodPut, url+"?tagging&versionId=null", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>", nil); code != 200 {
		t.Fatalf("tag the oldest: %d %s", code, b)
	}
	if got := get(); got != "v1" {
		t.Errorf("after tagging the oldest version: %q, want v1", got)
	}
	if _, _, _ = status(t, http.MethodDelete, url+"?versionId="+v1, "", nil); get() != "before versioning" {
		t.Error("the object from before versioning is not what is left")
	}
}

// A new version or a delete marker wrote the record of the version before it
// back as it had read it, without a lock set since.
func TestNewVersionsKeepALockSetMeanwhile(t *testing.T) {
	h, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	for name, next := range map[string]func(key string) error{
		"put": func(key string) error {
			_, err := h.objects.writeObject(newObject{bucket: "b", key: key, body: strings.NewReader("new"), size: 3})
			return err
		},
		"delete": func(key string) error {
			_, err := h.objects.deleteOneObject("b", key, "", "Enabled", false)
			return err
		},
	} {
		_, hd, _ := status(t, http.MethodPut, ts.URL+"/b/"+name, "old", nil)
		id := hd.Get("X-Amz-Version-Id")
		stale, err := store.GetObjectMeta("b", name)
		if err != nil {
			t.Fatal(err)
		}
		if code, _, b := status(t, http.MethodPut, ts.URL+"/b/"+name+"?legal-hold", "<LegalHold><Status>ON</Status></LegalHold>", nil); code != 200 {
			t.Fatalf("hold: %d %s", code, b)
		}
		plain := h.objects.store
		h.objects.store = staleStore{plain, *stale} // this node has not heard of the hold
		if err := next(name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		h.objects.store = plain
		if v, err := store.GetObjectVersion("b", name, id); err != nil || !v.LegalHold || v.IsLatest {
			t.Errorf("%s: the version before lost its hold or stayed latest: %+v %v", name, v, err)
		}
	}
}

type staleStore struct {
	metadata.StoreAPI
	old metadata.ObjectMeta
}

func (s staleStore) GetObjectMeta(string, string) (*metadata.ObjectMeta, error) {
	m := s.old
	return &m, nil
}
func (s staleStore) GetObjectMetaConsistent(string, string) (*metadata.ObjectMeta, error) {
	m := s.old
	return &m, nil
}

func TestConditionalWrites(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	none := map[string]string{"If-None-Match": "*"}
	put := func(key string, h map[string]string) int {
		code, _, _ := status(t, http.MethodPut, ts.URL+"/b/"+key, "x", h)
		return code
	}
	if a, b := put("lock", none), put("lock", none); a != 200 || b != 412 {
		t.Errorf("create twice: %d %d", a, b)
	}
	// A copy and a multipart upload replaced the object all the same.
	if code := put("other", nil); code != 200 {
		t.Fatal(code)
	}
	if code := put("lock", map[string]string{"If-None-Match": "*", "X-Amz-Copy-Source": "/b/other"}); code != 412 {
		t.Errorf("conditional copy over an object: %d", code)
	}
	complete := func(key string) int {
		id := startUpload(t, ts, "b", key)
		_, h, _ := status(t, http.MethodPut, ts.URL+"/b/"+key+"?partNumber=1&uploadId="+id, "part", nil)
		code, _, _ := status(t, http.MethodPost, ts.URL+"/b/"+key+"?uploadId="+id, string(completeBody(1, h.Get("ETag"))), none)
		return code
	}
	if a, b := complete("lock"), complete("fresh"); a != 412 || b != 200 {
		t.Errorf("conditional multipart: over an object %d, new key %d", a, b)
	}
	// A deleted key is free again, with versioning too.
	if err := store.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if code := put("tf.lock", none); code != 200 {
			t.Errorf("round %d: create after a delete: %d", i, code)
		}
		if code, _, _ := status(t, http.MethodDelete, ts.URL+"/b/tf.lock", "", nil); code != 204 {
			t.Fatal(code)
		}
	}
}

func TestConditionalCreateHasOneWinner(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 5; round++ {
		var wg sync.WaitGroup
		var mu sync.Mutex
		won := 0
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, _, _ := status(t, http.MethodPut, fmt.Sprintf("%s/b/l%d", ts.URL, round), "x", map[string]string{"If-None-Match": "*"})
				mu.Lock()
				defer mu.Unlock()
				if code == 200 {
					won++
				} else if code != 412 {
					t.Errorf("status %d", code)
				}
			}()
		}
		wg.Wait()
		if won != 1 {
			t.Errorf("round %d: %d winners", round, won)
		}
	}
}

// Uploads, deletes, tags and holds of one key at once: whatever is left has a
// record that describes its data.
func TestRecordAndDataStayTogether(t *testing.T) {
	h, store, engine, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	url := ts.URL + "/b/k"
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				switch (w + i) % 4 {
				case 0, 1:
					status(t, http.MethodPut, url, strings.Repeat("x", 1+(w*40+i)%97), nil)
				case 2:
					status(t, http.MethodPut, url+"?tagging", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>", nil)
				case 3:
					status(t, http.MethodDelete, url, "", nil)
				}
			}
		}()
	}
	wg.Wait()
	m, err := store.GetObjectMeta("b", "k")
	size, derr := engine.ObjectSize("b", "k")
	if (err == nil) != (derr == nil) || err == nil && m.Size != size {
		t.Errorf("record %+v (%v), data %d bytes (%v)", m, err, size, derr)
	}
	if err == nil {
		rc, _, _ := engine.GetObject("b", "k")
		defer func() { _ = rc.Close() }()
		if !h.objects.localCopyContentMatches(rc, m) {
			t.Error("the record has the ETag of other content")
		}
	}
}

func TestContentUnderAFolderName(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	for versioning, want := range map[string]int{"": 200, "Suspended": 400, "Enabled": 200} {
		if versioning != "" {
			if err := store.SetBucketVersioning("b", versioning); err != nil {
				t.Fatal(err)
			}
		} else if err := store.SetBucketVersioning("b", ""); err != nil {
			t.Skip("no way back to unversioned")
		}
		key := "/b/docs" + versioning + "/"
		if code, _, _ := status(t, http.MethodPut, ts.URL+key, "content", nil); code != want {
			t.Errorf("versioning %q: %d, want %d", versioning, code, want)
		}
		if code, _, _ := status(t, http.MethodPut, ts.URL+key, "", nil); code != 200 {
			t.Errorf("versioning %q: an empty folder: %d", versioning, code)
		}
	}
	// What an older version stored there is not answered as empty.
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "old/", VersionID: "null", Size: 100, ETag: "e"}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := status(t, http.MethodGet, ts.URL+"/b/old/", "", nil); code != 500 {
		t.Errorf("content that cannot be read: %d", code)
	}
}

// A source fetched from another node is fetched whole for a copy, whatever range
// the request names: only a part copy reads a range.
func TestCopyIgnoresARangeMeantForParts(t *testing.T) {
	h, store, engine, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "elsewhere", Size: 10, ETag: "e"}); err != nil {
		t.Fatal(err)
	}
	h.objects.dataHolderFallback = func(http.ResponseWriter, *http.Request, string, string) (bool, bool) { return false, false }
	var asked []int64
	h.objects.fetchCopy = func(_ context.Context, _ metadata.ObjectMeta, off, n int64) (storage.ReadSeekCloser, int64, error) {
		asked = append(asked, off, n)
		s, err := storage.StageCopy(engine.DataDir(), strings.NewReader("0123456789"), 10)
		if err != nil {
			return nil, 0, err
		}
		r, err := s.Open()
		return r, 10, err
	}
	src := map[string]string{"X-Amz-Copy-Source": "/b/elsewhere", "X-Amz-Copy-Source-Range": "bytes=2-5"}
	if code, _, b := status(t, http.MethodPut, ts.URL+"/b/copy", "", src); code != 200 {
		t.Fatalf("copy: %d %s", code, b)
	}
	if n, err := engine.ObjectSize("b", "copy"); err != nil || n != 10 {
		t.Errorf("the copy has %d bytes (%v), want 10", n, err)
	}
	id := startUpload(t, ts, "b", "parts")
	if code, _, b := status(t, http.MethodPut, ts.URL+"/b/parts?partNumber=1&uploadId="+id, "", src); code != 200 {
		t.Fatalf("part copy: %d %s", code, b)
	}
	if want := []int64{0, -1, 2, 4}; !slices.Equal(asked, want) {
		t.Errorf("fetched %v, want %v", asked, want)
	}
}

// An object that exists, whose data no node could deliver: just written, its
// copies are on their way, and "not found" would read as deleted. Long after,
// the data is missing.
func TestReadOfDataStillOnItsWayIsARetry(t *testing.T) {
	h, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, m := range []metadata.ObjectMeta{{Key: "new", LastModified: now}, {Key: "old", LastModified: now - 3600}} {
		m.Bucket, m.Size, m.ETag = "b", 4, "e"
		if err := store.PutObjectMeta(m); err != nil {
			t.Fatal(err)
		}
		m.VersionID = "0000000000000001aa"
		if err := store.PutObjectVersion(m); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string, headers map[string]string) int {
		code, _, _ := status(t, http.MethodGet, ts.URL+"/b/"+path, "", headers)
		return code
	}
	if code := get("new", nil); code != 404 {
		t.Errorf("a single server has nobody to wait for: %d", code)
	}
	h.objects.dataHolderFallback = func(http.ResponseWriter, *http.Request, string, string) (bool, bool) { return false, false }
	for path, want := range map[string]int{"new": 503, "old": 404, "new?versionId=0000000000000001aa": 503, "old?versionId=0000000000000001aa": 404} {
		if code := get(path, nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	if code := get("new", map[string]string{"X-VaultS3-Data-Fallback": "node-2"}); code != 404 {
		t.Errorf("asked by another node, which has others to ask: %d, want 404", code)
	}
}

// A delete waits while another change of the key is being recorded. The test
// above needs luck to see a delete that does not.
func TestDeleteWaitsForAChangeBeingRecorded(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	for _, versioning := range []string{"", "Enabled", "Suspended"} {
		bucket := "b" + strings.ToLower(versioning)
		if err := store.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		if versioning != "" {
			if err := store.SetBucketVersioning(bucket, versioning); err != nil {
				t.Fatal(err)
			}
		}
		url := ts.URL + "/" + bucket + "/k"
		if code, _, _ := status(t, http.MethodPut, url, "data", nil); code != 200 {
			t.Fatalf("setup: %d", code)
		}
		unlock := storage.LockCommit(bucket, "k")
		done := make(chan int, 1)
		go func() {
			code, _, _ := status(t, http.MethodDelete, url, "", nil)
			done <- code
		}()
		select {
		case code := <-done:
			t.Errorf("versioning %q: the delete did not wait: %d", versioning, code)
			unlock()
			continue
		case <-time.After(300 * time.Millisecond):
		}
		unlock()
		select {
		case code := <-done:
			if code != 204 {
				t.Errorf("versioning %q: %d, want 204", versioning, code)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("versioning %q: the delete never went on", versioning)
		}
	}
}

// Data that none of its holders has, but another node does, proven to be this
// object: written while the cluster was forming, it was "not found".
func TestReadFindsDataOnANodeThatIsNoHolder(t *testing.T) {
	h, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	m := metadata.ObjectMeta{Bucket: "b", Key: "k", Size: 4, ETag: "e", LastModified: time.Now().Unix() - 3600}
	if err := store.PutObjectMeta(m); err != nil {
		t.Fatal(err)
	}
	m.VersionID = "0000000000000001aa"
	if err := store.PutObjectVersion(m); err != nil {
		t.Fatal(err)
	}
	unreachable, fetched := false, 0
	h.objects.dataHolderFallback = func(http.ResponseWriter, *http.Request, string, string) (bool, bool) { return false, unreachable }
	var fail error
	h.objects.fetchCopy = func(ctx context.Context, m metadata.ObjectMeta, _, _ int64) (storage.ReadSeekCloser, int64, error) {
		fetched++
		if _, bounded := ctx.Deadline(); !bounded || m.ETag != "e" {
			t.Errorf("asked without a time limit, or for another object: %v", m)
		}
		if fail != nil {
			return nil, 0, fail
		}
		return nopReadSeekCloser{strings.NewReader("data")}, 4, nil
	}
	for _, path := range []string{"/b/k", "/b/k?versionId=0000000000000001aa"} {
		get := func(headers map[string]string) (int, string) {
			code, _, body := status(t, http.MethodGet, ts.URL+path, "", headers)
			return code, body
		}
		fail, unreachable, fetched = nil, false, 0
		if code, body := get(nil); code != 200 || body != "data" {
			t.Errorf("%s: %d %q", path, code, body)
		}
		if code, body := get(map[string]string{"Range": "bytes=1-2"}); code != 206 || body != "at" {
			t.Errorf("%s: a range: %d %q", path, code, body)
		}
		fetched = 0
		if code, _ := get(map[string]string{"X-VaultS3-Data-Fallback": "node-2"}); code != 404 || fetched != 0 {
			t.Errorf("%s: asked by another node: %d, and it asked %d times itself", path, code, fetched)
		}
		unreachable = true
		if code, _ := get(nil); code != 503 || fetched != 0 {
			t.Errorf("%s: a holder cannot be reached: %d, asked %d", path, code, fetched)
		}
		unreachable, fail = false, context.DeadlineExceeded
		if code, _ := get(nil); code != 503 {
			t.Errorf("%s: too slow: %d, want a retry", path, code)
		}
		fail = io.ErrUnexpectedEOF
		if code, _ := get(nil); code != 404 {
			t.Errorf("%s: nobody has it: %d", path, code)
		}
	}
}

type nopReadSeekCloser struct{ io.ReadSeeker }

func (nopReadSeekCloser) Close() error { return nil }

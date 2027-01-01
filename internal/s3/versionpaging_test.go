package s3

import (
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

type pagedVersion struct {
	Key       string `xml:"Key"`
	VersionId string `xml:"VersionId"`
}

type pagedVersionsResult struct {
	IsTruncated         bool           `xml:"IsTruncated"`
	NextKeyMarker       string         `xml:"NextKeyMarker"`
	NextVersionIdMarker string         `xml:"NextVersionIdMarker"`
	Versions            []pagedVersion `xml:"Version"`
	DeleteMarkers       []pagedVersion `xml:"DeleteMarker"`
}

func newVersionPagingHandler(t *testing.T) (*ObjectHandler, *metadata.Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := metadata.NewStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	engine, err := storage.NewFileSystem(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	return &ObjectHandler{store: store, mpStore: store, engine: engine}, store
}

// pageAllVersions follows NextKeyMarker / NextVersionIdMarker to the end, as
// an SDK paginator does, and returns every entry seen with its count.
func pageAllVersions(t *testing.T, h *ObjectHandler, bucket string, maxKeys int) map[string]int {
	t.Helper()
	seen := map[string]int{}
	km, vm := "", ""
	for page := 0; page < 100; page++ {
		q := url.Values{}
		q.Set("max-keys", fmt.Sprint(maxKeys))
		if km != "" {
			q.Set("key-marker", km)
			q.Set("version-id-marker", vm)
		}
		rec := httptest.NewRecorder()
		h.ListObjectVersions(rec, httptest.NewRequest("GET", "/"+bucket+"?versions&"+q.Encode(), nil), bucket)
		var r pagedVersionsResult
		if err := xml.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatal(err, rec.Body.String())
		}
		if n := len(r.Versions) + len(r.DeleteMarkers); n > maxKeys {
			t.Fatalf("page %d has %d entries, max-keys %d", page, n, maxKeys)
		}
		for _, v := range append(r.Versions, r.DeleteMarkers...) {
			seen[v.Key+"/"+v.VersionId]++
		}
		if !r.IsTruncated {
			return seen
		}
		km, vm = r.NextKeyMarker, r.NextVersionIdMarker
	}
	t.Fatal("pagination did not end")
	return nil
}

func putTestVersions(t *testing.T, h *ObjectHandler, store *metadata.Store, bucket, key string, n int) []string {
	t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		id := h.nextVersionID(bucket, key)
		ids = append(ids, id)
		m := metadata.ObjectMeta{Bucket: bucket, Key: key, VersionID: id, IsLatest: true, ETag: fmt.Sprint(i), Size: 1, LastModified: int64(200 + i)}
		if err := store.PutObjectVersion(m); err != nil {
			t.Fatal(err)
		}
		if err := store.PutObjectMeta(m); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// Null (pre-versioning) entries are merged into a page of real versions. The
// page used to be cut in the newest-first response order, which dropped the
// oldest version of the last key while the marker pointed past it, so that
// version was never listed on any page.
func TestListObjectVersionsPagingWithNullVersions(t *testing.T) {
	for _, maxKeys := range []int{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprint("max-keys=", maxKeys), func(t *testing.T) {
			h, store := newVersionPagingHandler(t)
			const bucket = "b"
			if err := store.CreateBucket(bucket); err != nil {
				t.Fatal(err)
			}
			// Pre-versioning objects, before, between and after versioned keys.
			for _, k := range []string{"a", "c", "e", "f"} {
				if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: k, ETag: "x", Size: 1, LastModified: 100}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
				t.Fatal(err)
			}
			want := []string{"a/null", "c/null", "e/null", "f/null"}
			for _, id := range putTestVersions(t, h, store, bucket, "b", 4) {
				want = append(want, "b/"+id)
			}
			for _, id := range putTestVersions(t, h, store, bucket, "d", 3) {
				want = append(want, "d/"+id)
			}
			seen := pageAllVersions(t, h, bucket, maxKeys)
			for _, w := range want {
				if seen[w] != 1 {
					t.Errorf("%s listed %d times, want once (all: %v)", w, seen[w], seen)
				}
			}
			if len(seen) != len(want) {
				t.Errorf("listed %d entries, want %d: %v", len(seen), len(want), seen)
			}
		})
	}
}

// A key whose latest pointer carries no version id but which also has version
// records lists its null version after the real ones. When a page ends inside
// that key, the next page must still list the null version.
func TestListObjectVersionsPagingNullAfterSplitKey(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	const bucket = "b"
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, id := range putTestVersions(t, h, store, bucket, "k", 3) {
		want = append(want, "k/"+id)
	}
	// Version records stay, the latest pointer becomes an unversioned object.
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: "k", ETag: "x", Size: 1, LastModified: 900}); err != nil {
		t.Fatal(err)
	}
	want = append(want, "k/null")
	for _, maxKeys := range []int{1, 2, 3} {
		seen := pageAllVersions(t, h, bucket, maxKeys)
		for _, w := range want {
			if seen[w] != 1 {
				t.Errorf("max-keys %d: %s listed %d times, want once (all: %v)", maxKeys, w, seen[w], seen)
			}
		}
	}
}

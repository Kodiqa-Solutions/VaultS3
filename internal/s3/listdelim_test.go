package s3

import (
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

type delimListResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextMarker            string `xml:"NextMarker"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// seedDelimBucket writes a bucket where two folders hold more keys than any
// max-keys used below, with plain keys before, between and after them, and
// one nested folder.
func seedDelimBucket(t *testing.T, store *metadata.Store, bucket string) {
	t.Helper()
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	keys := []string{"a.txt", "big0", "z.txt"}
	for i := 0; i < 120; i++ {
		keys = append(keys, fmt.Sprintf("big/%05d", i))
	}
	for i := 0; i < 40; i++ {
		keys = append(keys, fmt.Sprintf("mid/%03d", i))
	}
	for i := 0; i < 5; i++ {
		keys = append(keys, fmt.Sprintf("big/sub/%d", i))
	}
	for _, k := range keys {
		if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: k, ETag: "x", Size: 1, LastModified: 100}); err != nil {
			t.Fatal(err)
		}
	}
}

func listDelim(t *testing.T, h *ObjectHandler, v2 bool, bucket string, q url.Values) delimListResult {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/"+bucket+"?"+q.Encode(), nil)
	if v2 {
		h.ListObjects(rec, req, bucket)
	} else {
		h.ListObjectsV1(rec, req, bucket)
	}
	var r delimListResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err, rec.Body.String())
	}
	return r
}

// pageAllV1 follows NextMarker as rclone does: a truncated page without one
// is a protocol error. It returns every key and common prefix seen, in order.
func pageAllV1(t *testing.T, h *ObjectHandler, bucket, prefix, delimiter string, maxKeys int) []string {
	t.Helper()
	var seen []string
	marker := ""
	for page := 0; page < 500; page++ {
		q := url.Values{}
		q.Set("prefix", prefix)
		q.Set("delimiter", delimiter)
		q.Set("max-keys", fmt.Sprint(maxKeys))
		q.Set("marker", marker)
		r := listDelim(t, h, false, bucket, q)
		if n := len(r.Contents) + len(r.CommonPrefixes); n > maxKeys {
			t.Fatalf("page %d has %d entries, max-keys %d", page, n, maxKeys)
		}
		var entries []string
		for _, c := range r.Contents {
			entries = append(entries, c.Key)
		}
		for _, p := range r.CommonPrefixes {
			entries = append(entries, p.Prefix)
		}
		sort.Strings(entries)
		seen = append(seen, entries...)
		if !r.IsTruncated {
			return seen
		}
		if r.NextMarker == "" {
			t.Fatalf("page %d after marker %q is truncated with no NextMarker (%d contents, %d prefixes)",
				page, marker, len(r.Contents), len(r.CommonPrefixes))
		}
		marker = r.NextMarker
	}
	t.Fatal("V1 pagination did not end")
	return nil
}

func pageAllV2(t *testing.T, h *ObjectHandler, bucket, prefix, delimiter string, maxKeys int) []string {
	t.Helper()
	var seen []string
	token := ""
	for page := 0; page < 500; page++ {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", prefix)
		q.Set("delimiter", delimiter)
		q.Set("max-keys", fmt.Sprint(maxKeys))
		if token != "" {
			q.Set("continuation-token", token)
		}
		r := listDelim(t, h, true, bucket, q)
		if n := len(r.Contents) + len(r.CommonPrefixes); n > maxKeys {
			t.Fatalf("page %d has %d entries, max-keys %d", page, n, maxKeys)
		}
		var entries []string
		for _, c := range r.Contents {
			entries = append(entries, c.Key)
		}
		for _, p := range r.CommonPrefixes {
			entries = append(entries, p.Prefix)
		}
		sort.Strings(entries)
		seen = append(seen, entries...)
		if !r.IsTruncated {
			return seen
		}
		if r.NextContinuationToken == "" {
			t.Fatalf("page %d is truncated with no NextContinuationToken", page)
		}
		token = r.NextContinuationToken
	}
	t.Fatal("V2 pagination did not end")
	return nil
}

func delimWant(prefix string) []string {
	if prefix == "big/" {
		var want []string
		for i := 0; i < 120; i++ {
			want = append(want, fmt.Sprintf("big/%05d", i))
		}
		return append(want, "big/sub/")
	}
	return []string{"a.txt", "big/", "big0", "mid/", "z.txt"}
}

// ListObjects V1 with a delimiter could not page past a common prefix that
// holds more than max-keys keys: the page was truncated with no NextMarker,
// the same prefix came back for any marker, and later keys were never listed.
func TestListObjectsV1DelimiterPagesPastLargePrefix(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	seedDelimBucket(t, store, "b")
	for _, prefix := range []string{"", "big/"} {
		for _, maxKeys := range []int{1, 2, 3, 7, 1000} {
			t.Run(fmt.Sprintf("prefix=%q/max-keys=%d", prefix, maxKeys), func(t *testing.T) {
				got := pageAllV1(t, h, "b", prefix, "/", maxKeys)
				if want := delimWant(prefix); !reflect.DeepEqual(got, want) {
					t.Errorf("listed %v, want %v", got, want)
				}
			})
		}
	}
}

// A V1 marker that is a common prefix, or a key inside one, skips the whole
// prefix, and the NextMarker of a page that ends on a prefix is that prefix.
func TestListObjectsV1MarkerInsidePrefix(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	seedDelimBucket(t, store, "b")
	for _, marker := range []string{"big/", "big/00005", "big/sub/3"} {
		q := url.Values{"delimiter": {"/"}, "marker": {marker}, "max-keys": {"1"}}
		r := listDelim(t, h, false, "b", q)
		if len(r.CommonPrefixes) != 0 || len(r.Contents) != 1 || r.Contents[0].Key != "big0" {
			t.Errorf("marker %q: got contents %v prefixes %v, want only big0", marker, r.Contents, r.CommonPrefixes)
		}
		if !r.IsTruncated || r.NextMarker != "big0" {
			t.Errorf("marker %q: truncated=%v NextMarker=%q, want true and big0", marker, r.IsTruncated, r.NextMarker)
		}
	}
	q := url.Values{"delimiter": {"/"}, "marker": {"a.txt"}, "max-keys": {"1"}}
	r := listDelim(t, h, false, "b", q)
	if len(r.CommonPrefixes) != 1 || r.CommonPrefixes[0].Prefix != "big/" || r.NextMarker != "big/" {
		t.Errorf("after a.txt: prefixes %v NextMarker %q, want big/ for both", r.CommonPrefixes, r.NextMarker)
	}
	// Without a delimiter nothing rolls up and the marker is a plain key.
	r = listDelim(t, h, false, "b", url.Values{"marker": {"big/00005"}, "max-keys": {"2"}})
	if len(r.Contents) != 2 || r.Contents[0].Key != "big/00006" || r.NextMarker != "big/00007" {
		t.Errorf("flat listing after big/00005: %v NextMarker %q", r.Contents, r.NextMarker)
	}
}

// V2 with continuation tokens already paged correctly; a start-after inside a
// common prefix must skip that prefix too, the way S3 does.
func TestListObjectsV2DelimiterPaging(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	seedDelimBucket(t, store, "b")
	for _, prefix := range []string{"", "big/"} {
		for _, maxKeys := range []int{1, 2, 3, 7, 1000} {
			got := pageAllV2(t, h, "b", prefix, "/", maxKeys)
			if want := delimWant(prefix); !reflect.DeepEqual(got, want) {
				t.Errorf("prefix %q max-keys %d: listed %v, want %v", prefix, maxKeys, got, want)
			}
		}
	}
	for _, sa := range []string{"big/", "big/00005"} {
		q := url.Values{"list-type": {"2"}, "delimiter": {"/"}, "start-after": {sa}, "max-keys": {"1"}}
		r := listDelim(t, h, true, "b", q)
		if len(r.CommonPrefixes) != 0 || len(r.Contents) != 1 || r.Contents[0].Key != "big0" {
			t.Errorf("start-after %q: got contents %v prefixes %v, want only big0", sa, r.Contents, r.CommonPrefixes)
		}
	}
	// A token from an older server that points at a plain key still works.
	q := url.Values{"list-type": {"2"}, "delimiter": {"/"}, "max-keys": {"1"},
		"continuation-token": {base64.StdEncoding.EncodeToString([]byte("a.txt"))}}
	r := listDelim(t, h, true, "b", q)
	if len(r.CommonPrefixes) != 1 || r.CommonPrefixes[0].Prefix != "big/" {
		t.Errorf("token a.txt: prefixes %v, want big/", r.CommonPrefixes)
	}
}

type delimVersionsResult struct {
	IsTruncated         bool           `xml:"IsTruncated"`
	NextKeyMarker       string         `xml:"NextKeyMarker"`
	NextVersionIdMarker string         `xml:"NextVersionIdMarker"`
	Versions            []pagedVersion `xml:"Version"`
	DeleteMarkers       []pagedVersion `xml:"DeleteMarker"`
	CommonPrefixes      []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// ListObjectVersions ignored the delimiter: every version under every folder
// came back flat and no CommonPrefixes were sent. With a delimiter a folder is
// one entry, and paging goes on past a folder with more versions than
// max-keys.
func TestListObjectVersionsDelimiter(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	const bucket = "b"
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	// A null version inside a folder and one at the top.
	for _, k := range []string{"mid/old", "top-null"} {
		if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: k, ETag: "x", Size: 1, LastModified: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"top-null/null": 1, "CP:big/": 1, "CP:mid/": 1}
	for _, k := range []string{"a", "big0", "z"} {
		for _, id := range putTestVersions(t, h, store, bucket, k, 2) {
			want[k+"/"+id] = 1
		}
	}
	for i := 0; i < 15; i++ {
		putTestVersions(t, h, store, bucket, fmt.Sprintf("big/%02d", i), 2)
	}
	putTestVersions(t, h, store, bucket, "mid/new", 3)

	for _, maxKeys := range []int{1, 2, 3, 5, 1000} {
		t.Run(fmt.Sprint("max-keys=", maxKeys), func(t *testing.T) {
			seen := map[string]int{}
			km, vm := "", ""
			for page := 0; ; page++ {
				if page > 200 {
					t.Fatal("pagination did not end")
				}
				q := url.Values{"delimiter": {"/"}, "max-keys": {fmt.Sprint(maxKeys)}}
				if km != "" {
					q.Set("key-marker", km)
					q.Set("version-id-marker", vm)
				}
				rec := httptest.NewRecorder()
				h.ListObjectVersions(rec, httptest.NewRequest("GET", "/"+bucket+"?versions&"+q.Encode(), nil), bucket)
				var r delimVersionsResult
				if err := xml.Unmarshal(rec.Body.Bytes(), &r); err != nil {
					t.Fatal(err, rec.Body.String())
				}
				n := len(r.Versions) + len(r.DeleteMarkers) + len(r.CommonPrefixes)
				if n > maxKeys {
					t.Fatalf("page %d has %d entries, max-keys %d", page, n, maxKeys)
				}
				for _, v := range append(r.Versions, r.DeleteMarkers...) {
					seen[v.Key+"/"+v.VersionId]++
				}
				for _, p := range r.CommonPrefixes {
					seen["CP:"+p.Prefix]++
				}
				if !r.IsTruncated {
					break
				}
				if n == 0 || r.NextKeyMarker == "" {
					t.Fatalf("page %d truncated with %d entries and key marker %q", page, n, r.NextKeyMarker)
				}
				km, vm = r.NextKeyMarker, r.NextVersionIdMarker
			}
			if !reflect.DeepEqual(seen, want) {
				t.Errorf("listed %v, want %v", seen, want)
			}
		})
	}

	// With the folder as prefix its own versions are listed.
	rec := httptest.NewRecorder()
	h.ListObjectVersions(rec, httptest.NewRequest("GET", "/"+bucket+"?versions&delimiter=/&prefix=mid/", nil), bucket)
	var r delimVersionsResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Versions) != 4 || len(r.CommonPrefixes) != 0 {
		t.Errorf("prefix mid/: %d versions %v prefixes, want 4 versions (3 + null)", len(r.Versions), r.CommonPrefixes)
	}
	// Without a delimiter the listing stays flat, as before.
	seen := pageAllVersions(t, h, bucket, 4)
	if len(seen) != 3*2+15*2+3+2 {
		t.Errorf("flat listing has %d versions", len(seen))
	}
}

// The same steps as ceph/s3-tests test_bucket_list_delimiter_prefix and its
// underscore variant, which the conformance gate does not run yet.
func TestListObjectsV1DelimiterPrefixCephSteps(t *testing.T) {
	for _, names := range [][]string{
		{"asdf", "boo/bar", "boo/baz/xyzzy", "cquux/thud", "cquux/bla"},
		{"_obj1_", "_under1/bar", "_under1/baz/xyzzy", "_under2/thud", "_under2/bla"},
	} {
		h, store := newVersionPagingHandler(t)
		if err := store.CreateBucket("b"); err != nil {
			t.Fatal(err)
		}
		for _, k := range names {
			if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: k, ETag: "x", Size: 1, LastModified: 100}); err != nil {
				t.Fatal(err)
			}
		}
		top, d1, d2 := names[0], names[1][:strings.Index(names[1], "/")+1], names[3][:strings.Index(names[3], "/")+1]
		steps := []struct {
			prefix, marker string
			maxKeys        int
			truncated      bool
			keys, prefixes []string
			next           string
		}{
			{"", "", 1, true, []string{top}, nil, top},
			{"", top, 1, true, nil, []string{d1}, d1},
			{"", d1, 1, false, nil, []string{d2}, ""},
			{"", "", 2, true, []string{top}, []string{d1}, d1},
			{"", d1, 2, false, nil, []string{d2}, ""},
			{d1, "", 1, true, []string{names[1]}, nil, names[1]},
			{d1, names[1], 1, false, nil, []string{d1 + "baz/"}, ""},
			{d1, "", 2, false, []string{names[1]}, []string{d1 + "baz/"}, ""},
		}
		for _, st := range steps {
			q := url.Values{"delimiter": {"/"}, "prefix": {st.prefix}, "marker": {st.marker}, "max-keys": {fmt.Sprint(st.maxKeys)}}
			r := listDelim(t, h, false, "b", q)
			var keys, prefixes []string
			for _, c := range r.Contents {
				keys = append(keys, c.Key)
			}
			for _, p := range r.CommonPrefixes {
				prefixes = append(prefixes, p.Prefix)
			}
			if r.IsTruncated != st.truncated || !reflect.DeepEqual(keys, st.keys) || !reflect.DeepEqual(prefixes, st.prefixes) || r.NextMarker != st.next {
				t.Errorf("prefix %q marker %q max %d: truncated=%v keys=%v prefixes=%v next=%q, want %v %v %v %q",
					st.prefix, st.marker, st.maxKeys, r.IsTruncated, keys, prefixes, r.NextMarker, st.truncated, st.keys, st.prefixes, st.next)
			}
		}
	}
}

// A folder whose every key has a delete marker as its latest version is not
// a common prefix: S3 lists only folders that hold a live object. A folder
// whose first key is deleted but a later one is live is still listed.
func TestListDelimiterSkipsFolderOfDeleteMarkers(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	const bucket = "b"
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
		t.Fatal(err)
	}
	putTestVersions(t, h, store, bucket, "keep.txt", 1)
	for _, k := range []string{"gone/file", "gone/sub/x", "mixed/a", "mixed/b", "zgone/f"} {
		putTestVersions(t, h, store, bucket, k, 1)
	}
	for _, k := range []string{"gone/file", "gone/sub/x", "mixed/a", "zgone/f"} {
		id := h.nextVersionID(bucket, k)
		m := metadata.ObjectMeta{Bucket: bucket, Key: k, VersionID: id, IsLatest: true, DeleteMarker: true, LastModified: 300}
		if err := store.PutObjectVersion(m); err != nil {
			t.Fatal(err)
		}
		if err := store.PutObjectMeta(m); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"keep.txt", "mixed/"}
	for _, v2 := range []bool{false, true} {
		for _, maxKeys := range []int{1, 2, 1000} {
			var got []string
			if v2 {
				got = pageAllV2(t, h, bucket, "", "/", maxKeys)
			} else {
				got = pageAllV1(t, h, bucket, "", "/", maxKeys)
			}
			sort.Strings(got)
			w := append([]string(nil), want...)
			sort.Strings(w)
			if !reflect.DeepEqual(got, w) {
				t.Errorf("v2=%v max-keys=%d: listed %v, want %v", v2, maxKeys, got, w)
			}
		}
	}
	// Inside the folder the deleted nested folder is not listed either.
	if got := pageAllV1(t, h, bucket, "gone/", "/", 1000); len(got) != 0 {
		t.Errorf("prefix gone/: listed %v, want nothing", got)
	}
}

// countingListStore counts the listing calls a versions page makes.
type countingListStore struct {
	metadata.StoreAPI
	calls int
}

func (c *countingListStore) ListObjectVersions(bucket, prefix, keyMarker, versionMarker string, maxKeys int) ([]metadata.ObjectMeta, bool, error) {
	c.calls++
	return c.StoreAPI.ListObjectVersions(bucket, prefix, keyMarker, versionMarker, maxKeys)
}

func (c *countingListStore) ListLatestObjects(bucket, prefix, startAfter string, maxKeys int) ([]metadata.ObjectMeta, bool, error) {
	c.calls++
	return c.StoreAPI.ListLatestObjects(bucket, prefix, startAfter, maxKeys)
}

// A versions listing with a delimiter over many small folders used to read
// the store again for every folder it rolled up (two leader round trips each
// on sharded metadata). The rest of a read is now used, so a page of small
// folders costs a few reads, with the same result.
func TestListObjectVersionsDelimiterReadsFewPages(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	const bucket = "b"
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for i := 0; i < 60; i++ {
		putTestVersions(t, h, store, bucket, fmt.Sprintf("d%02d/f", i), 2)
		want[fmt.Sprintf("d%02d/", i)] = true
	}
	putTestVersions(t, h, store, bucket, "big/f", 80)
	want["big/"] = true
	counter := &countingListStore{StoreAPI: store}
	h.store = counter
	rec := httptest.NewRecorder()
	h.ListObjectVersions(rec, httptest.NewRequest("GET", "/"+bucket+"?versions&delimiter=/", nil), bucket)
	var r delimVersionsResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err, rec.Body.String())
	}
	got := map[string]bool{}
	for _, p := range r.CommonPrefixes {
		got[p.Prefix] = true
	}
	if !reflect.DeepEqual(got, want) || len(r.Versions) != 0 || r.IsTruncated {
		t.Errorf("listed prefixes %v versions %d truncated %v", got, len(r.Versions), r.IsTruncated)
	}
	t.Logf("%d folders in %d store reads", len(want), counter.calls)
	if counter.calls > 10 {
		t.Errorf("a page of %d folders took %d store reads", len(want), counter.calls)
	}
}

// Paging a delimited versions listing lists each version outside a folder
// and each folder exactly once, for folders of every size and any max-keys,
// the same as rolling up the flat listing.
func TestListObjectVersionsDelimiterMatchesFlat(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	const bucket = "b"
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"n0", "f3/null", "g/h/null"} {
		if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: bucket, Key: k, ETag: "x", Size: 1, LastModified: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
		t.Fatal(err)
	}
	sizes := []int{1, 3, 1, 40, 2, 1, 33, 1, 1, 5}
	for i, n := range sizes {
		putTestVersions(t, h, store, bucket, fmt.Sprintf("f%d/k", i), n)
		putTestVersions(t, h, store, bucket, fmt.Sprintf("k%d", i), 1+i%3)
		if i%4 == 0 {
			putTestVersions(t, h, store, bucket, fmt.Sprintf("g/h%d/x", i), n)
		}
	}
	want := map[string]int{}
	for e := range pageAllVersions(t, h, bucket, 1000) {
		key := e[:strings.LastIndex(e, "/")]
		if cp := delimitedPrefix(key, "", "/"); cp != "" {
			want["CP:"+cp] = 1
		} else {
			want[e] = 1
		}
	}
	for _, maxKeys := range []int{1, 2, 3, 4, 7, 31, 33, 1000} {
		seen := map[string]int{}
		km, vm := "", ""
		for page := 0; ; page++ {
			if page > 500 {
				t.Fatal("pagination did not end")
			}
			q := url.Values{"delimiter": {"/"}, "max-keys": {fmt.Sprint(maxKeys)}}
			if km != "" {
				q.Set("key-marker", km)
				q.Set("version-id-marker", vm)
			}
			rec := httptest.NewRecorder()
			h.ListObjectVersions(rec, httptest.NewRequest("GET", "/"+bucket+"?versions&"+q.Encode(), nil), bucket)
			var r delimVersionsResult
			if err := xml.Unmarshal(rec.Body.Bytes(), &r); err != nil {
				t.Fatal(err, rec.Body.String())
			}
			if n := len(r.Versions) + len(r.DeleteMarkers) + len(r.CommonPrefixes); n > maxKeys || (r.IsTruncated && n == 0) {
				t.Fatalf("max-keys %d page %d has %d entries, truncated %v", maxKeys, page, n, r.IsTruncated)
			}
			for _, v := range append(r.Versions, r.DeleteMarkers...) {
				seen[v.Key+"/"+v.VersionId]++
			}
			for _, p := range r.CommonPrefixes {
				seen["CP:"+p.Prefix]++
			}
			if !r.IsTruncated {
				break
			}
			km, vm = r.NextKeyMarker, r.NextVersionIdMarker
		}
		if !reflect.DeepEqual(seen, want) {
			t.Errorf("max-keys %d: listed %v, want %v", maxKeys, seen, want)
		}
	}
}

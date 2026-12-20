package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/api"
	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

func TestCopyFetcherTakesOnlyTheObjectItself(t *testing.T) {
	defer func(d time.Duration) { copyFetchPatience = d }(copyFetchPatience)
	copyFetchPatience = 300 * time.Millisecond
	fs, err := storage.NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const good, stale = "new content", "old content"
	sum := md5.Sum([]byte(good))
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	node := func(data, recorded string, ranged bool) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if recorded != "" {
				w.Header().Set(api.CopyETagHeader, recorded)
			}
			out := data
			if q := r.URL.Query().Get("range"); q != "" && ranged {
				var off, n int
				_, _ = fmt.Sscanf(q, "%d,%d", &off, &n)
				w.Header().Set(api.CopySizeHeader, fmt.Sprint(len(data)))
				out = data[off : off+n]
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(out)))
			_, _ = io.WriteString(w, out)
		}))
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://")
	}
	release := make(chan struct{})
	frozen := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); frozen.Close() })
	ice := strings.TrimPrefix(frozen.URL, "http://")
	for name, c := range map[string]struct {
		nodes map[string]string
		off   int64
		n     int64
		want  string
	}{
		"recorded wins over stale and frozen": {map[string]string{"a": node(stale, "", true), "b": node(good, etag, true), "c": ice}, 0, -1, good},
		"a part":                              {map[string]string{"b": node(good, etag, true)}, 4, 7, "content"},
		"a part from an older node":           {map[string]string{"b": node(good, etag, false)}, 4, 7, "content"},
		"unrecorded with the right content":   {map[string]string{"a": node(good, "", true)}, 4, 7, "content"},
		"only a stale copy":                   {map[string]string{"a": node(stale, "", true)}, 0, -1, ""},
		"only another object":                 {map[string]string{"a": node(good, `"other"`, true)}, 0, -1, ""},
	} {
		cfg := &config.Config{}
		cfg.Cluster.NodeID = "self"
		c.nodes["self"] = "127.0.0.1:1"
		fetch := copyFetcher(fs, func() map[string]string { return c.nodes }, cfg)
		rc, size, err := fetch(context.Background(), metadata.ObjectMeta{Bucket: "b", Key: "k", ETag: etag, Size: int64(len(good))}, c.off, c.n)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: accepted", name)
				_ = rc.Close()
			}
			continue
		}
		if err != nil || size != int64(len(good)) {
			t.Errorf("%s: size %d, %v", name, size, err)
			continue
		}
		if _, err := rc.Seek(c.off, io.SeekStart); err != nil {
			t.Errorf("%s: seek: %v", name, err)
		}
		if b, err := io.ReadAll(rc); err != nil || string(b) != c.want {
			t.Errorf("%s: %q %v, want %q", name, b, err, c.want)
		}
		_ = rc.Close()
	}
}

// A copy without a record, whose content cannot be checked against the ETag,
// may be what the object replaced. A version ID is used once, and proves it.
func TestCopyFetcherRefusesWhatNothingProves(t *testing.T) {
	fs, err := storage.NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const data = "old content"
	recorded := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if recorded != "" {
			w.Header().Set(api.CopyETagHeader, recorded)
		}
		w.Header().Set(api.CopyVersionHeader, r.URL.Query().Get("version"))
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = io.WriteString(w, data)
	}))
	defer srv.Close()
	plain := strings.Repeat("0", 32)
	for name, c := range map[string]struct {
		m         metadata.ObjectMeta
		encrypted bool
		recorded  string
		ok        bool
	}{
		"multipart":              {metadata.ObjectMeta{ETag: plain + "-2"}, false, "", false},
		"multipart, recorded":    {metadata.ObjectMeta{ETag: plain + "-2"}, false, plain + "-2", true},
		"encrypted":              {metadata.ObjectMeta{ETag: plain}, true, "", false},
		"customer key":           {metadata.ObjectMeta{ETag: plain, SSECustomerKeyMD5: "k"}, false, "", false},
		"null version":           {metadata.ObjectMeta{ETag: plain + "-2", VersionID: "null"}, false, "", false},
		"a version of multipart": {metadata.ObjectMeta{ETag: plain + "-2", VersionID: "0000000000000001aa"}, false, "", true},
	} {
		cfg := &config.Config{}
		cfg.Encryption.Enabled, recorded = c.encrypted, c.recorded
		c.m.Bucket, c.m.Key, c.m.Size = "b", "k", int64(len(data))
		rc, _, err := copyFetcher(fs, func() map[string]string { return map[string]string{"a": strings.TrimPrefix(srv.URL, "http://")} }, cfg)(context.Background(), c.m, 0, -1)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v, want it taken: %v", name, err, c.ok)
		}
		if err == nil {
			_ = rc.Close()
		}
	}
}

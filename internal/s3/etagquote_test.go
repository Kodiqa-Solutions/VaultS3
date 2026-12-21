package s3

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// Erasure coding stores the ETag of a large object without quotes. The record
// keeps that form, which nodes compare with each other, but every answer to a
// client carries it quoted, as S3 does.
func TestAnUnquotedStoredETagIsAnsweredQuoted(t *testing.T) {
	_, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if resp := doSigned(t, http.MethodPut, ts.URL+"/b/k", []byte("payload")); resp.StatusCode != http.StatusOK {
		t.Fatalf("put: %d", resp.StatusCode)
	}
	meta, err := store.GetObjectMeta("b", "k")
	if err != nil {
		t.Fatal(err)
	}
	bare := strings.Trim(meta.ETag, `"`)
	meta.ETag = bare
	if err := store.PutObjectMeta(*meta); err != nil {
		t.Fatal(err)
	}
	want := `"` + bare + `"`
	for _, m := range []string{http.MethodHead, http.MethodGet} {
		resp := doSigned(t, m, ts.URL+"/b/k", nil)
		resp.Body.Close()
		if got := resp.Header.Get("ETag"); got != want {
			t.Errorf("%s: ETag %s, want %s", m, got, want)
		}
	}
	for _, q := range []string{"?list-type=2", "?versions", ""} {
		resp := doSigned(t, http.MethodGet, ts.URL+"/b"+q, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), "<ETag>&#34;"+bare+"&#34;</ETag>") && !strings.Contains(string(body), "<ETag>\""+bare+"\"</ETag>") {
			t.Errorf("list %q: no quoted ETag in %s", q, body)
		}
	}
	resp := doSignedWithHeaders(t, http.MethodGet, ts.URL+"/b/k", nil, map[string]string{"If-None-Match": want})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified || resp.Header.Get("ETag") != want {
		t.Errorf("If-None-Match: %d ETag %s", resp.StatusCode, resp.Header.Get("ETag"))
	}
}

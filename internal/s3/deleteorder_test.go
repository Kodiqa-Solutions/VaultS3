package s3

import (
	"io"
	"net/http"
	"testing"
)

// getBody GETs url and returns the status and the body.
func getBody(t *testing.T, url string) (int, string) {
	t.Helper()
	resp := doSigned(t, http.MethodGet, url, nil)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func putVersion(t *testing.T, url, body string) string {
	t.Helper()
	resp := doSigned(t, http.MethodPut, url, []byte(body))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT %s: %d", url, resp.StatusCode)
	}
	return resp.Header.Get("X-Amz-Version-Id")
}

// A DeleteObject ?versionId whose metadata delete fails must leave the
// version whole. The bytes went first, so the version stayed listed and
// answered HEAD while GET answered 404, and replica repair logged "no
// surviving copy" for it forever (seen on a sharded cluster right after a node
// restart, with "shard has no leader").
func TestFailedVersionDeleteKeepsTheData(t *testing.T) {
	store, real, ts := newFailingMetaServer(t)
	if err := real.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	v1 := putVersion(t, ts.URL+"/b/k", "one")
	v2 := putVersion(t, ts.URL+"/b/k", "two")
	if v1 == "" || v2 == "" {
		t.Fatal("no version ids")
	}
	store.failDeleteVersion = true
	for _, v := range []string{v1, v2} { // a noncurrent one and the current one
		resp := doSigned(t, http.MethodDelete, ts.URL+"/b/k?versionId="+v, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("DELETE ?versionId=%s: %d, want 503", v, resp.StatusCode)
		}
	}
	store.failDeleteVersion = false
	for v, want := range map[string]string{v1: "one", v2: "two"} {
		if code, body := getBody(t, ts.URL+"/b/k?versionId="+v); code != http.StatusOK || body != want {
			t.Fatalf("GET ?versionId=%s after the failed delete: %d %q, want 200 %q", v, code, body, want)
		}
	}
	// Once the store works again the delete goes through.
	resp := doSigned(t, http.MethodDelete, ts.URL+"/b/k?versionId="+v1, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE after recovery: %d", resp.StatusCode)
	}
	if code, _ := getBody(t, ts.URL+"/b/k?versionId="+v1); code != http.StatusNotFound {
		t.Fatalf("GET of the deleted version: %d, want 404", code)
	}
}

// The same for an object of a bucket without versioning.
func TestFailedDeleteKeepsTheData(t *testing.T) {
	store, _, ts := newFailingMetaServer(t)
	putVersion(t, ts.URL+"/b/k", "data")
	store.failDelete = true
	resp := doSigned(t, http.MethodDelete, ts.URL+"/b/k", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("DELETE: %d, want 503", resp.StatusCode)
	}
	store.failDelete = false
	if code, body := getBody(t, ts.URL+"/b/k"); code != http.StatusOK || body != "data" {
		t.Fatalf("GET after the failed delete: %d %q, want 200 \"data\"", code, body)
	}
}

// A bucket with versioning suspended replaces the null version with a null
// delete marker, and its data goes. A failure on the way keeps it.
func TestFailedSuspendedDeleteKeepsTheNullVersion(t *testing.T) {
	store, real, ts := newFailingMetaServer(t)
	if err := real.SetBucketVersioning("b", "Suspended"); err != nil {
		t.Fatal(err)
	}
	putVersion(t, ts.URL+"/b/k", "null data")
	store.failDeleteVersion = true
	resp := doSigned(t, http.MethodDelete, ts.URL+"/b/k", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("DELETE: %d, want 503", resp.StatusCode)
	}
	store.failDeleteVersion = false
	if code, body := getBody(t, ts.URL+"/b/k"); code != http.StatusOK || body != "null data" {
		t.Fatalf("GET after the failed delete: %d %q", code, body)
	}
}

// An object from before versioning, in a bucket now suspended, is named by the
// latest pointer until the null marker replaces it: a marker write that fails
// must leave its data.
func TestFailedSuspendedDeleteKeepsAPreVersioningObject(t *testing.T) {
	store, real, ts := newFailingMetaServer(t)
	putVersion(t, ts.URL+"/b/k", "old data")
	if err := real.SetBucketVersioning("b", "Suspended"); err != nil {
		t.Fatal(err)
	}
	store.failVersion = true
	resp := doSigned(t, http.MethodDelete, ts.URL+"/b/k", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("DELETE: %d, want 503", resp.StatusCode)
	}
	store.failVersion = false
	if code, body := getBody(t, ts.URL+"/b/k"); code != http.StatusOK || body != "old data" {
		t.Fatalf("GET after the failed delete: %d %q", code, body)
	}
	// And a working delete still removes it, data included.
	resp = doSigned(t, http.MethodDelete, ts.URL+"/b/k", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE after recovery: %d", resp.StatusCode)
	}
	if code, _ := getBody(t, ts.URL+"/b/k"); code != http.StatusNotFound {
		t.Fatalf("GET after the delete: %d, want 404", code)
	}
}

// The null version hidden behind a delete marker keeps its bytes at the plain
// path. A failed delete of it by version id keeps them.
func TestFailedDeleteOfHiddenNullVersionKeepsTheData(t *testing.T) {
	store, real, ts := newFailingMetaServer(t)
	putVersion(t, ts.URL+"/b/k", "pre")
	if err := real.SetBucketVersioning("b", "Enabled"); err != nil {
		t.Fatal(err)
	}
	resp := doSigned(t, http.MethodDelete, ts.URL+"/b/k", nil) // a marker hides it
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE (marker): %d", resp.StatusCode)
	}
	store.failDeleteVersion = true
	resp = doSigned(t, http.MethodDelete, ts.URL+"/b/k?versionId=null", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("DELETE ?versionId=null: %d, want 503", resp.StatusCode)
	}
	store.failDeleteVersion = false
	if code, body := getBody(t, ts.URL+"/b/k?versionId=null"); code != http.StatusOK || body != "pre" {
		t.Fatalf("GET ?versionId=null after the failed delete: %d %q", code, body)
	}
}

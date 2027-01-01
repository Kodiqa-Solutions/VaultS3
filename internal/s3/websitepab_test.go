package s3

import (
	"io"
	"net/http"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// A website configuration waived authentication for every plain GET and HEAD
// in the bucket, and the website handler checked neither Public Access Block
// nor the bucket policy. So a bucket with Public Access Block on, or with a
// policy denying everyone s3:GetObject on a prefix, still handed every object
// to an anonymous visitor, and anyone allowed only s3:PutBucketWebsite could
// publish the whole bucket. A website still needs no public-read policy (a
// documented VaultS3 behaviour), but both of those now stop it.
func TestWebsiteHonoursPublicAccessBlockAndPolicyDeny(t *testing.T) {
	e := newFixEnv(t)
	for _, b := range []string{"site", "sitepab", "sitedeny"} {
		e.admin(t, http.MethodPut, "/"+b, "").must(t, "bucket "+b)
		e.admin(t, http.MethodPut, "/"+b+"/index.html", "home").must(t, "index "+b)
		e.admin(t, http.MethodPut, "/"+b+"/private/secret.txt", "SECRET").must(t, "secret "+b)
		e.admin(t, http.MethodPut, "/"+b+"/private/index.html", "PRIVATE-HOME").must(t, "private index "+b)
		e.admin(t, http.MethodPut, "/"+b+"/docs/index.html", "PRIVATE-HOME").must(t, "docs index "+b)
		if err := e.store.PutWebsiteConfig(b, metadata.WebsiteConfig{IndexDocument: "index.html"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store.PutPublicAccessBlock("sitepab", metadata.PublicAccessBlockConfig{BlockPublicAcls: true, IgnorePublicAcls: true, BlockPublicPolicy: true, RestrictPublicBuckets: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.PutBucketPolicy("sitedeny", []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::sitedeny/private/*"},{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::sitedeny/docs/index.html"}]}`)); err != nil {
		t.Fatal(err)
	}
	anon := func(method, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, e.ts.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, tc := range []struct {
		method, path string
		want         int
		body         string
	}{
		// A plain website bucket stays public, as before.
		{http.MethodGet, "/site/", http.StatusOK, "home"},
		{http.MethodGet, "/site/private/secret.txt", http.StatusOK, "SECRET"},
		{http.MethodHead, "/site/index.html", http.StatusOK, ""},
		// Public Access Block keeps every object private.
		{http.MethodGet, "/sitepab/", http.StatusForbidden, ""},
		{http.MethodGet, "/sitepab/index.html", http.StatusForbidden, ""},
		{http.MethodGet, "/sitepab/private/secret.txt", http.StatusForbidden, ""},
		{http.MethodHead, "/sitepab/index.html", http.StatusForbidden, ""},
		// A Deny covers what it names, the rest of the site is served.
		{http.MethodGet, "/sitedeny/", http.StatusOK, "home"},
		{http.MethodGet, "/sitedeny/private/secret.txt", http.StatusForbidden, ""},
		{http.MethodHead, "/sitedeny/private/secret.txt", http.StatusForbidden, ""},
		// A directory request is judged by the index document it would serve.
		{http.MethodGet, "/sitedeny/private/", http.StatusForbidden, ""},
		{http.MethodGet, "/sitedeny/docs/", http.StatusForbidden, ""},
		{http.MethodGet, "/site/docs/", http.StatusOK, "PRIVATE-HOME"},
	} {
		code, body := anon(tc.method, tc.path)
		if code != tc.want {
			t.Errorf("anonymous %s %s: %d %q, want %d", tc.method, tc.path, code, body, tc.want)
			continue
		}
		if tc.want == http.StatusOK && tc.method == http.MethodGet && body != tc.body {
			t.Errorf("anonymous GET %s: body %q, want %q", tc.path, body, tc.body)
		}
		if tc.want != http.StatusOK && (body == "SECRET" || body == "home" || body == "PRIVATE-HOME") {
			t.Errorf("anonymous %s %s leaked the object: %q", tc.method, tc.path, body)
		}
	}
	// The owner still reads the blocked objects with a signed request.
	if r := e.admin(t, http.MethodGet, "/sitepab/private/secret.txt", ""); r.code != http.StatusOK {
		t.Errorf("signed GET on a Public Access Block website bucket: %d, want 200", r.code)
	}
}

package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/iam"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	s3auth "github.com/Kodiqa-Solutions/VaultS3/internal/s3"
)

// The dashboard authorizes on its own path, not through the S3 authenticator, so
// the external authorizer has to be wired there separately. Same semantics, a
// second place to get them wrong (issue #52).

func consoleWebhook(t *testing.T, allow bool) (string, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		json.NewEncoder(w).Encode(iam.AuthResponse{Allow: allow})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &calls
}

// consoleUser sets up a non-admin session holding a policy that allows reading
// the bucket, so the only thing left to decide is what the webhook says.
func consoleUser(t *testing.T, h *APIHandler, store *metadata.Store) string {
	t.Helper()
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket"],"Resource":["arn:aws:s3:::b"]}]}`
	if err := store.CreateIAMPolicy(metadata.IAMPolicy{Name: "ro", Document: doc}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateIAMUser(metadata.IAMUser{Name: "bob", PolicyARNs: []string{"ro"}}); err != nil {
		t.Fatal(err)
	}
	tok, err := h.jwt.Generate("bob", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func attachExternal(t *testing.T, h *APIHandler, url string, authoritative bool) {
	t.Helper()
	a := s3auth.NewAuthenticator("admin", "secret", nil, nil, nil)
	e, err := iam.NewExternalAuth(iam.ExternalAuthConfig{URL: url, Authoritative: authoritative, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	a.SetExternalAuth(e)
	h.SetS3Authenticator(a)
}

// Baseline: without the webhook this session can list the bucket. If this ever
// stops being true the denial tests below prove nothing.
func TestConsoleExternalBaselineAllows(t *testing.T) {
	h, store := newTestAPI(t)
	tok := consoleUser(t, h, store)
	if rr := doRequest(h, "GET", "/buckets/b/objects", nil, tok); rr.Code == http.StatusForbidden {
		t.Fatalf("the IAM policy alone did not permit the listing (%d)", rr.Code)
	}
}

func TestConsoleExternalDenialBlocksTheDashboard(t *testing.T) {
	h, store := newTestAPI(t)
	tok := consoleUser(t, h, store)
	url, calls := consoleWebhook(t, false)
	attachExternal(t, h, url, false)

	if rr := doRequest(h, "GET", "/buckets/b/objects", nil, tok); rr.Code != http.StatusForbidden {
		t.Fatalf("the webhook denied but the dashboard served it (%d)", rr.Code)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("webhook calls = %d, want 1", got)
	}
}

func TestConsoleExternalAllowLetsItThrough(t *testing.T) {
	h, store := newTestAPI(t)
	tok := consoleUser(t, h, store)
	url, _ := consoleWebhook(t, true)
	attachExternal(t, h, url, false)

	if rr := doRequest(h, "GET", "/buckets/b/objects", nil, tok); rr.Code == http.StatusForbidden {
		t.Fatalf("IAM and the webhook both allowed but the dashboard refused (%d)", rr.Code)
	}
}

// Admin is exempt on the console path too, for the same break-glass reason.
func TestConsoleExternalNeverAppliesToAdmin(t *testing.T) {
	h, store := newTestAPI(t)
	consoleUser(t, h, store)
	url, calls := consoleWebhook(t, false)
	attachExternal(t, h, url, true)

	admin, err := h.jwt.Generate("admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rr := doRequest(h, "GET", "/buckets/b/objects", nil, admin); rr.Code == http.StatusForbidden {
		t.Fatalf("admin was refused by the console webhook (%d)", rr.Code)
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("admin was put to the webhook (%d calls), want 0", got)
	}
}

// An unreachable endpoint must deny here too, not fall through to the IAM answer.
func TestConsoleExternalUnreachableDenies(t *testing.T) {
	h, store := newTestAPI(t)
	tok := consoleUser(t, h, store)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	attachExternal(t, h, url, false)

	if rr := doRequest(h, "GET", "/buckets/b/objects", nil, tok); rr.Code != http.StatusForbidden {
		t.Fatalf("an unreachable authorizer let the dashboard through (%d)", rr.Code)
	}
}

// Regression (GHSA-wp9p-qv7c-7763): an authoritative webhook that allows
// everything reopened in the dashboard what a Deny had closed, on every route
// that reads, writes or deletes an object. It still grants what nothing denies.
func TestConsoleDenyIsFinalWithAnAuthoritativeWebhook(t *testing.T) {
	const (
		list    = `{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::b"}`
		deny    = `{"Effect":"Deny","Action":"s3:*","Resource":"arn:aws:s3:::b/secret/*"}`
		denyAll = `{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::b/secret/*"}`
	)
	doc := func(stmts ...string) string {
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(stmts, ",") + `]}`
	}
	for name, c := range map[string]struct {
		user, bucket string
		closed       []string // keys nobody may reach
	}{
		"a Deny in a user's policy":   {doc(list, deny), "", []string{"secret/a"}},
		"a Deny in the bucket policy": {doc(list), doc(denyAll), []string{"secret/a"}},
		"a policy that is unreadable": {`{"Statement":`, "", []string{"secret/a", "open/a"}},
		"no Deny":                     {doc(list), "", nil},
	} {
		for _, key := range []string{"secret/a", "open/a"} {
			closed := slices.Contains(c.closed, key)
			for _, route := range []string{"download", "zip", "upload", "delete", "bulk-delete"} {
				h, store := newTestAPI(t)
				if err := store.CreateBucket("b"); err != nil {
					t.Fatal(err)
				}
				uploadAs(t, h, getToken(t, h), "b", key, "before")
				if err := store.CreateIAMPolicy(metadata.IAMPolicy{Name: "p", Document: c.user}); err != nil {
					t.Fatal(err)
				}
				if err := store.CreateIAMUser(metadata.IAMUser{Name: "bob", PolicyARNs: []string{"p"}}); err != nil {
					t.Fatal(err)
				}
				if c.bucket != "" {
					if err := store.PutBucketPolicy("b", []byte(c.bucket)); err != nil {
						t.Fatal(err)
					}
				}
				tok, err := h.jwt.Generate("bob", time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				var asked sync.Map
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var q iam.AuthRequest
					_ = json.NewDecoder(r.Body).Decode(&q)
					asked.Store(q.Resource, true)
					_ = json.NewEncoder(w).Encode(iam.AuthResponse{Allow: true})
				}))
				attachExternal(t, h, srv.URL, true)

				reached := false
				switch route {
				case "download":
					rr := doRequest(h, "GET", "/buckets/b/download/"+key, nil, tok)
					reached = strings.Contains(rr.Body.String(), "before")
				case "zip":
					rr := doRequest(h, "GET", "/buckets/b/download-zip?keys="+url.QueryEscape(key), nil, tok)
					if zr, err := zip.NewReader(bytes.NewReader(rr.Body.Bytes()), int64(rr.Body.Len())); err == nil {
						for _, f := range zr.File {
							reached = reached || f.Name == key
						}
					}
				case "upload":
					uploadAs(t, h, tok, "b", key, "after!")
					reached = readLatest(t, h, "b", key) == "after!"
				case "delete":
					doRequest(h, "DELETE", "/buckets/b/objects/"+key, nil, tok)
					_, err := store.GetObjectMeta("b", key)
					reached = err != nil
				case "bulk-delete":
					doRequest(h, "POST", "/buckets/b/bulk-delete", map[string][]string{"keys": {key}}, tok)
					_, err := store.GetObjectMeta("b", key)
					reached = err != nil
				}
				srv.Close()
				if reached == closed {
					t.Errorf("%s: %s of %s went through: %v, want %v", name, route, key, reached, !closed)
				}
				if _, ok := asked.Load("arn:aws:s3:::b/" + key); ok && closed {
					t.Errorf("%s: %s of %s was put to the webhook", name, route, key)
				}
			}
		}
	}
}

// uploadAs uploads one file into the folder of key, as the dashboard does.
func uploadAs(t *testing.T, h *APIHandler, token, bucket, key, content string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", path.Base(key))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(content))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/api/v1/buckets/"+bucket+"/upload?prefix="+url.QueryEscape(strings.TrimSuffix(key, path.Base(key))), &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(httptest.NewRecorder(), req)
}

// consoleSession is bob's session under one policy, and a webhook that allows all.
func consoleSession(t *testing.T, h *APIHandler, store *metadata.Store, policy string, webhook bool) string {
	t.Helper()
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateIAMPolicy(metadata.IAMPolicy{Name: "p", Document: policy}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateIAMUser(metadata.IAMUser{Name: "bob", PolicyARNs: []string{"p"}}); err != nil {
		t.Fatal(err)
	}
	if webhook {
		u, _ := consoleWebhook(t, true)
		attachExternal(t, h, u, true)
	}
	tok, err := h.jwt.Generate("bob", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// A Deny on everything but one folder covers "any key" in the bucket, which is
// what the bulk routes ask first. The folder stays usable, the rest closed.
func TestConsoleDenyOutsideAFolderKeepsTheFolder(t *testing.T) {
	h, store := newTestAPI(t)
	tok := consoleSession(t, h, store, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:*","NotResource":["arn:aws:s3:::b","arn:aws:s3:::b/home/bob/*"]}]}`, true)
	for key, mine := range map[string]bool{"home/bob/a": true, "home/eve/a": false} {
		uploadAs(t, h, tok, "b", key, "x")
		if _, err := store.GetObjectMeta("b", key); (err == nil) != mine {
			t.Errorf("upload of %s: stored %v, want %v", key, err == nil, mine)
		}
		uploadAs(t, h, getToken(t, h), "b", key, "x")
		rr := doRequest(h, "GET", "/buckets/b/download-zip?keys="+url.QueryEscape(key), nil, tok)
		got := false
		if zr, err := zip.NewReader(bytes.NewReader(rr.Body.Bytes()), int64(rr.Body.Len())); err == nil {
			for _, f := range zr.File {
				got = got || f.Name == key
			}
		}
		if got != mine {
			t.Errorf("zip of %s: %v, want %v", key, got, mine)
		}
		doRequest(h, "POST", "/buckets/b/bulk-delete", map[string][]string{"keys": {key}}, tok)
		if _, err := store.GetObjectMeta("b", key); (err != nil) != mine {
			t.Errorf("bulk delete of %s: gone %v, want %v", key, err != nil, mine)
		}
	}
}

// A user whose listing is limited to a folder opens that folder, and nothing
// else, also not by naming a prefix on a route that does not keep to it.
func TestConsoleListingLimitedToAFolder(t *testing.T) {
	for _, webhook := range []bool{true, false} {
		h, store := newTestAPI(t)
		tok := consoleSession(t, h, store, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::b"},{"Effect":"Deny","Action":"s3:ListBucket","Resource":"arn:aws:s3:::b","Condition":{"StringNotLike":{"s3:prefix":"home/bob/*"}}}]}`, webhook)
		for path, want := range map[string]int{
			"/buckets/b/objects?prefix=home/bob/":    200,
			"/buckets/b/search?q=a&prefix=home/bob/": 200,
			"/buckets/b/objects?prefix=home/eve/":    403,
			"/buckets/b/objects":                     403,
			"/buckets/b/snapshots?prefix=home/bob/":  403,
			"/buckets/b?prefix=home/bob/":            403,
		} {
			if rr := doRequest(h, "GET", path, nil, tok); rr.Code != want {
				t.Errorf("webhook %v: %s: %d, want %d", webhook, path, rr.Code, want)
			}
		}
	}
}

// "*" stood for "any key", so a bucket policy did not cover an object of that name.
func TestConsoleBucketPolicyCoversAnObjectNamedStar(t *testing.T) {
	h, store := newTestAPI(t)
	tok := consoleSession(t, h, store, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"arn:aws:s3:::b/*"}]}`, false)
	uploadAs(t, h, getToken(t, h), "b", "*", "x")
	if rr := doRequest(h, "GET", "/buckets/b/download/%2A", nil, tok); rr.Code != 200 {
		t.Fatalf("setup: %d", rr.Code)
	}
	if err := store.PutBucketPolicy("b", []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::b/*"}]}`)); err != nil {
		t.Fatal(err)
	}
	if rr := doRequest(h, "GET", "/buckets/b/download/%2A", nil, tok); rr.Code != 403 {
		t.Errorf("download: %d, want 403", rr.Code)
	}
	if rr := doRequest(h, "DELETE", "/buckets/b/objects/%2A", nil, tok); rr.Code != 403 {
		t.Errorf("delete: %d, want 403", rr.Code)
	}
}

// The node that owns a key stores it under the name that was authorized.
func TestForwardedUploadKeepsItsKey(t *testing.T) {
	owner, ownerStore := newTestAPI(t)
	h, store := newTestAPI(t)
	key := []byte(strings.Repeat("k", 32))
	owner.SetJWTSigningKey(key)
	h.SetJWTSigningKey(key)
	if err := ownerStore.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	tok := consoleSession(t, h, store, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"arn:aws:s3:::b/*"},{"Effect":"Deny","Action":"s3:*","Resource":"arn:aws:s3:::b/secret/*"}]}`, false)
	srv := httptest.NewServer(owner)
	defer srv.Close()
	h.SetClusterRouting(nil, func(string, string) (string, bool) { return strings.TrimPrefix(srv.URL, "http://"), true })
	names := []string{"secret\tarrow.txt", "dir/plain.txt", "dir/quote\"s.txt", "dir/žuti čaj 100%.txt", "dir/zero\u200bwidth"}
	for _, name := range names {
		uploadAs(t, h, tok, "b", name, "x")
		if _, err := ownerStore.GetObjectMeta("b", name); err != nil {
			t.Errorf("%q is not stored under its name: %v", name, err)
		}
	}
	all, folders, _, _, err := ownerStore.ListLatestObjectsDelimited("b", "secret/", "/", "", 100)
	if err != nil || len(all)+len(folders) != 0 {
		t.Errorf("stored in a folder that is closed: %v %v (%v)", all, folders, err)
	}
}

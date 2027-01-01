package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/cluster"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// consoleCluster is n nodes, each with a key of its own, that know each other.
// asked counts the questions about sessions each of them got.
func consoleCluster(t *testing.T, names ...string) (nodes map[string]*APIHandler, stop map[string]func(), asked map[string]*atomic.Int32) {
	t.Helper()
	nodes, stop, asked = map[string]*APIHandler{}, map[string]func(){}, map[string]*atomic.Int32{}
	addrs := map[string]string{}
	for _, name := range names {
		h, _ := newTestAPI(t)
		count := &atomic.Int32{}
		answer := h.ClusterConsoleSessionHandler("cluster-secret")
		mux := http.NewServeMux()
		mux.HandleFunc("/cluster/console-session", func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			answer(w, r)
		})
		mux.HandleFunc("/cluster/admin-credentials", h.ClusterCredentialsHandler("cluster-secret"))
		mux.Handle("/api/v1/", h)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		nodes[name], stop[name], asked[name] = h, srv.Close, count
		addrs[name] = strings.TrimPrefix(srv.URL, "http://")
	}
	for name, h := range nodes {
		h.SetClusterInfo(name, func() map[string]string { return addrs }, "cluster-secret")
	}
	return nodes, stop, asked
}

func TestSessionOfAnotherNode(t *testing.T) {
	nodes, stop, asked := consoleCluster(t, "n1", "n2")
	n1, n2 := nodes["n1"], nodes["n2"]
	me := func(h *APIHandler, token string) int { return doRequest(h, "GET", "/auth/me", nil, token).Code }
	token := getToken(t, n1)
	for i := 0; i < 5; i++ {
		if code := me(n2, token); code != 200 {
			t.Fatalf("a session of n1 on n2: %d", code)
		}
	}
	if got := asked["n1"].Load(); got != 1 {
		t.Errorf("n1 was asked %d times for 5 requests", got)
	}
	parts := strings.Split(token, ".")
	user, err := n1.newSession("bob", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	expired, _ := n1.newSession("admin", -time.Minute)
	unknown, _ := n1.jwtService().generate("admin", time.Hour, "n9")
	nameless, _ := n1.jwtService().Generate("admin", time.Hour)
	for name, bad := range map[string]string{
		"another user's claims under a valid signature": parts[0] + "." + strings.Split(user, ".")[1] + "." + parts[2],
		"no signature":          parts[0] + "." + parts[1] + ".",
		"expired":               expired,
		"a node nobody knows":   unknown,
		"from an older version": nameless,
		"garbage":               "a.b.c",
	} {
		if code := me(n2, bad); code != 401 {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
	// A session of n2 itself, forged: n2 does not ask itself.
	forged, _ := NewJWTService([]byte(strings.Repeat("x", 32))).generate("admin", time.Hour, "n2")
	if code := me(n2, forged); code != 401 || asked["n2"].Load() != 0 {
		t.Errorf("a forged session of its own: %d, asked itself %d times", code, asked["n2"].Load())
	}
	// Its node cannot be asked: good for a while for who was let in before, and for nobody else.
	fresh, _ := n1.newSession("admin", time.Hour)
	stop["n1"]()
	for id, s := range n2.peerSessions.m {
		s.asked, s.accepted = s.asked.Add(-time.Minute), s.accepted.Add(-time.Minute)
		n2.peerSessions.m[id] = s
	}
	if code := me(n2, token); code != 200 {
		t.Errorf("n1 is restarting: %d", code)
	}
	if code := me(n2, fresh); code != 401 {
		t.Errorf("never seen before, and nobody to ask: %d", code)
	}
	for id, s := range n2.peerSessions.m {
		s.asked, s.accepted = s.asked.Add(-sessionGrace), s.accepted.Add(-sessionGrace)
		n2.peerSessions.m[id] = s
	}
	if code := me(n2, token); code != 401 {
		t.Errorf("n1 is gone for long: %d", code)
	}
}

// A changed password ends the sessions of that node on the others too.
func TestEndedSessionEndsOnTheOtherNodes(t *testing.T) {
	nodes, _, _ := consoleCluster(t, "n1", "n2")
	token := getToken(t, nodes["n1"])
	if rr := doRequest(nodes["n2"], "GET", "/auth/me", nil, token); rr.Code != 200 {
		t.Fatalf("setup: %d", rr.Code)
	}
	nodes["n1"].SetJWTSigningKey([]byte(strings.Repeat("n", 32)))
	for id, s := range nodes["n2"].peerSessions.m {
		s.asked, s.accepted = s.asked.Add(-sessionFresh), s.accepted.Add(-sessionFresh)
		nodes["n2"].peerSessions.m[id] = s
	}
	for i := 0; i < 2; i++ { // the refusal holds, not the time before it
		if rr := doRequest(nodes["n2"], "GET", "/auth/me", nil, token); rr.Code != 401 {
			t.Errorf("after the password change: %d", rr.Code)
		}
	}
}

func TestSessionQuestionsNeedASignature(t *testing.T) {
	h, _ := newTestAPI(t)
	token := getToken(t, h)
	ask := func(server string, prepare func(r *http.Request)) int {
		r := httptest.NewRequest("POST", "/cluster/console-session", strings.NewReader(token))
		prepare(r)
		rr := httptest.NewRecorder()
		h.ClusterConsoleSessionHandler(server)(rr, r)
		return rr.Code
	}
	for name, c := range map[string]struct {
		prepare func(*http.Request)
		want    int
	}{
		"signed":                        {func(r *http.Request) { cluster.SignPeerCall(r, "s", []byte(token)) }, 200},
		"signed with another secret":    {func(r *http.Request) { cluster.SignPeerCall(r, "x", []byte(token)) }, 403},
		"signed for another body":       {func(r *http.Request) { cluster.SignPeerCall(r, "s", []byte("x")) }, 403},
		"the secret that any node adds": {func(r *http.Request) { r.Header.Set(clusterSecretHeader, "s") }, 403},
		"nothing":                       {func(*http.Request) {}, 403},
		"a signature sent on for a client": {func(r *http.Request) {
			cluster.SignPeerCall(r, "s", []byte(token))
			r.Header.Set(forwardedByHeader, "n2")
		}, 403},
	} {
		if code := ask("s", c.prepare); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	if code := ask("", func(r *http.Request) { cluster.SignPeerCall(r, "", []byte(token)) }); code != 403 {
		t.Errorf("a cluster without a secret: %d", code)
	}
}

// With a key of its own on each node, as in a real cluster, the owner stores a
// forwarded file, and does not send it on although it sees another owner.
func TestForwardedUploadBetweenNodesWithTheirOwnKeys(t *testing.T) {
	nodes, _, _ := consoleCluster(t, "n1", "n2")
	n1, n2 := nodes["n1"], nodes["n2"]
	for _, h := range nodes {
		if err := h.store.CreateBucket("b"); err != nil {
			t.Fatal(err)
		}
	}
	addrs := n1.clusterNodeAddrs()
	n1.SetClusterRouting(nil, func(string, string) []string { return []string{addrs["n2"]} })
	n2.SetClusterRouting(nil, func(string, string) []string { return []string{addrs["n1"]} })
	uploadAs(t, n1, getToken(t, n1), "b", "dir/file", "content")
	if got := readLatest(t, n2, "b", "dir/file"); got != "content" {
		t.Errorf("on the owner: %q", got)
	}
}

// The dashboard asks the other nodes for data this one does not have, and does
// not call an object missing that it only cannot read now.
func TestDashboardReadsDataOfAnotherNode(t *testing.T) {
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", Size: 4, ETag: "e"}); err != nil {
		t.Fatal(err)
	}
	tok := getToken(t, h)
	get := func(key string) (int, string) {
		rr := doRequest(h, "GET", "/buckets/b/download/"+key, nil, tok)
		return rr.Code, rr.Body.String()
	}
	if code, _ := get("k"); code != 404 {
		t.Errorf("a single server without the data: %d", code)
	}
	var fail error
	h.SetObjectOpener(func(ctx context.Context, m metadata.ObjectMeta) (io.ReadCloser, int64, error) {
		if _, bounded := ctx.Deadline(); !bounded || m.ETag != "e" {
			t.Errorf("no time limit, or another object: %+v", m)
		}
		return io.NopCloser(strings.NewReader("data")), 4, fail
	})
	if code, body := get("k"); code != 200 || body != "data" {
		t.Errorf("from another node: %d %q", code, body)
	}
	fail = io.ErrUnexpectedEOF
	if code, _ := get("k"); code != 503 {
		t.Errorf("no node can deliver it now: %d", code)
	}
	if code, _ := get("none"); code != 404 {
		t.Errorf("no such object: %d", code)
	}
}

// A node a file belongs on is down, which the cluster has not noticed yet: the next
// one gets it. With none left the upload fails, and is not stored where nobody
// would look for it.
func TestUploadGoesToTheNextNodeThatMayHoldIt(t *testing.T) {
	nodes, stop, _ := consoleCluster(t, "n1", "n2", "n3")
	n1 := nodes["n1"]
	for _, h := range nodes {
		if err := h.store.CreateBucket("b"); err != nil {
			t.Fatal(err)
		}
	}
	addrs := n1.clusterNodeAddrs()
	stop["n2"]()
	content := strings.Repeat("content", 20000)
	for key, c := range map[string]struct {
		targets []string
		on      *APIHandler
	}{
		"next":  {[]string{addrs["n2"], addrs["n3"]}, nodes["n3"]},
		"here":  {[]string{addrs["n2"], ""}, n1},
		"first": {[]string{addrs["n3"], ""}, nodes["n3"]},
		"none":  {[]string{addrs["n2"]}, nil},
	} {
		n1.SetClusterRouting(nil, func(string, string) []string { return c.targets })
		uploadAs(t, n1, getToken(t, n1), "b", key, content)
		for name, h := range nodes {
			if _, err := h.store.GetObjectMeta("b", key); (err == nil) != (h == c.on) {
				t.Errorf("%s: on %s: %v", key, name, err == nil)
			}
		}
		if c.on != nil {
			if got := readLatest(t, c.on, "b", key); got != content {
				t.Errorf("%s: %d bytes, want %d", key, len(got), len(content))
			}
		}
	}
}

// An owner that takes the file and never answers.
func TestUploadDoesNotWaitForAFrozenNode(t *testing.T) {
	defer func(d time.Duration) { forwardPatience = d }(forwardPatience)
	forwardPatience = 200 * time.Millisecond
	release := make(chan struct{})
	frozen := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer frozen.Close()
	defer close(release)
	h, _ := newTestAPI(t)
	r := httptest.NewRequest("POST", "/", nil)
	slow := io.MultiReader(strings.NewReader("a"), &pausing{d: 500 * time.Millisecond}, strings.NewReader("b"))
	start := time.Now()
	if _, err := h.forwardUpload(r, strings.TrimPrefix(frozen.URL, "http://"), "b", "k", "text/plain", slow); err == nil {
		t.Error("no answer, and no error")
	}
	if took := time.Since(start); took < 600*time.Millisecond || took > 10*time.Second {
		t.Errorf("gave up after %v: a slow client is not the node's fault, a silent node is not waited for", took)
	}
}

// pausing is a client that sends nothing for a while.
type pausing struct{ d time.Duration }

func (p *pausing) Read([]byte) (int, error) { time.Sleep(p.d); return 0, io.EOF }

// The slash at the end of a folder marker's name was cut off: the dashboard deleted,
// and downloaded, the object of that name instead.
func TestDashboardKeepsTheSlashOfAFolderMarker(t *testing.T) {
	h, store := newTestAPI(t)
	tok := getToken(t, h)
	for _, versioning := range []string{"Enabled", "Suspended"} {
		bucket := "b" + strings.ToLower(versioning)
		if err := store.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		if err := store.SetBucketVersioning(bucket, versioning); err != nil {
			t.Fatal(err)
		}
		uploadAs(t, h, tok, bucket, "a", "keep me")
		for _, path := range []string{"a/", "a%2F"} {
			if rr := doRequest(h, "GET", "/buckets/"+bucket+"/download/"+path, nil, tok); strings.Contains(rr.Body.String(), "keep me") {
				t.Errorf("%s: download of %s gives the object a", versioning, path)
			}
			doRequest(h, "DELETE", "/buckets/"+bucket+"/objects/"+path, nil, tok)
			if m, err := store.GetObjectMeta(bucket, "a"); err != nil || m.DeleteMarker {
				t.Errorf("%s: deleting %s deleted the object a", versioning, path)
			}
		}
		if rr := doRequest(h, "GET", "/buckets/"+bucket+"/objects/", nil, tok); rr.Code != 200 {
			t.Errorf("a listing with a slash at its end: %d", rr.Code)
		}
	}
}

// What the dashboard writes is noted and copied to the other nodes at once, as an
// S3 upload is: files, new versions, the null version, and a rollback.
func TestDashboardWritesAreCopiedToTheOtherNodes(t *testing.T) {
	h, store := newTestAPI(t)
	index, err := metadata.OpenCopyIndex(filepath.Join(t.TempDir(), "copies.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	h.SetCopyIndex(index)
	var sent []string
	h.SetPlacementReplicator(func(bucket, key, versionID, etag string, size int64) {
		m, err := store.GetObjectMeta(bucket, key)
		if err != nil || m.ETag != etag || m.VersionID != versionID || m.Size != size {
			t.Errorf("sent before it is recorded, or another object: %+v %v", m, err)
		}
		if noted, _, ok := index.Entry(bucket, key, versionID); !ok || noted != etag {
			t.Errorf("%s: the local file is noted as %q (%v), want %q", bucket, noted, ok, etag)
		}
		sent = append(sent, bucket)
	})
	tok := getToken(t, h)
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
		uploadAs(t, h, tok, bucket, "k", "one")
	}
	first, err := store.GetObjectMeta("benabled", "k")
	if err != nil {
		t.Fatal(err)
	}
	if rr := doRequest(h, "POST", "/versions/rollback", map[string]string{"bucket": "benabled", "key": "k", "versionId": first.VersionID}, tok); rr.Code != 200 {
		t.Errorf("rollback: %d %s", rr.Code, rr.Body)
	}
	if got := strings.Join(sent, " "); got != "b benabled bsuspended benabled" {
		t.Errorf("copied: %s", got)
	}
}

// What a bulk route sends on says how the client came: over TLS, and from where.
func TestBulkRequestsKeepTheClientsConnection(t *testing.T) {
	h, _ := newTestAPI(t)
	var got *http.Request
	h.SetClusterRouting(func(w http.ResponseWriter, r *http.Request, _, _ string) bool {
		got = r
		w.WriteHeader(http.StatusNoContent)
		return true
	}, nil)
	r := httptest.NewRequest("POST", "https://host/api/v1/buckets/b/bulk-delete", nil)
	r.RemoteAddr = "192.0.2.7:1234"
	if handled, _, _ := h.proxyConsoleRequest(r, http.MethodDelete, "b", "objects", "a/", nil); !handled {
		t.Fatal("not sent on")
	}
	if got.TLS == nil || got.RemoteAddr != r.RemoteAddr || got.URL.Path != "/api/v1/buckets/b/objects/a/" {
		t.Errorf("sent on as %s, TLS %v, from %s", got.URL.Path, got.TLS != nil, got.RemoteAddr)
	}
}

// A new admin password holds on every node, and ends every session. A node that
// missed it is named, and its admin sessions count nowhere else; files still go to
// and from it.
func TestNewAdminPasswordReachesEveryNode(t *testing.T) {
	nodes, stop, _ := consoleCluster(t, "n1", "n2", "n3")
	login := func(h *APIHandler, secret string) (int, string) {
		rr := doRequest(h, "POST", "/auth/login", loginRequest{AccessKey: "admin", SecretKey: secret}, "")
		var out struct{ Token string }
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out.Token
	}
	change := func(h *APIHandler, from, to string) map[string]string {
		t.Helper()
		_, token := login(h, from)
		rr := doRequest(h, "PUT", "/settings/credentials", map[string]string{"currentSecretKey": from, "newAccessKey": "admin", "newSecretKey": to}, token)
		var out map[string]string
		if err := json.Unmarshal(rr.Body.Bytes(), &out); rr.Code != 200 || err != nil {
			t.Fatalf("change: %d %s", rr.Code, rr.Body)
		}
		return out
	}
	old := map[string]string{}
	for name, h := range nodes {
		_, old[name] = login(h, "secret")
		for _, other := range nodes { // known everywhere before the change
			if rr := doRequest(other, "GET", "/auth/me", nil, old[name]); rr.Code != 200 {
				t.Fatalf("setup: %d", rr.Code)
			}
		}
	}
	if out := change(nodes["n1"], "secret", "second-secret"); out["warning"] != "" {
		t.Errorf("all nodes are up: %s", out["warning"])
	}
	for name, h := range nodes {
		if code, _ := login(h, "secret"); code != 401 {
			t.Errorf("%s: the old password: %d", name, code)
		}
		if code, _ := login(h, "second-secret"); code != 200 {
			t.Errorf("%s: the new password: %d", name, code)
		}
		for from, token := range old {
			if rr := doRequest(h, "GET", "/auth/me", nil, token); rr.Code != 401 {
				t.Errorf("%s: the session from before the change, of %s: %d", name, from, rr.Code)
			}
		}
	}

	// n3 misses the next change.
	addrs := nodes["n1"].clusterNodeAddrs()
	n3 := addrs["n3"]
	addrs["n3"] = "127.0.0.1:1"
	if out := change(nodes["n1"], "second-secret", "third-secret"); !strings.Contains(out["warning"], "n3") || strings.Contains(out["warning"], "n2") {
		t.Errorf("warning %q, want n3 named", out["warning"])
	}
	addrs["n3"] = n3
	_, stale := login(nodes["n3"], "second-secret")
	if rr := doRequest(nodes["n1"], "GET", "/auth/me", nil, stale); rr.Code != 401 {
		t.Errorf("an admin session won with the old password on n3, used on n1: %d", rr.Code)
	}
	for _, h := range nodes {
		if err := h.store.CreateBucket("b"); err != nil {
			t.Fatal(err)
		}
	}
	nodes["n3"].SetClusterRouting(nil, func(string, string) []string { return []string{addrs["n1"]} })
	uploadAs(t, nodes["n3"], stale, "b", "k", "content")
	if got := readLatest(t, nodes["n1"], "b", "k"); got != "content" {
		t.Errorf("a file n3 sends on: %q", got)
	}
	stop["n2"]()
}

func TestNewCredentialsFromANodeNeedTheClusterSecret(t *testing.T) {
	h, _ := newTestAPI(t)
	for name, c := range map[string]struct {
		secret, body string
		want         int
	}{
		"no secret":    {"", `{"accessKey":"admin","secretKey":"another-secret"}`, 403},
		"wrong secret": {"x", `{"accessKey":"admin","secretKey":"another-secret"}`, 403},
		"too short":    {"s", `{"accessKey":"admin","secretKey":"short"}`, 400},
		"no key":       {"s", `{"secretKey":"another-secret"}`, 400},
	} {
		r := httptest.NewRequest("POST", "/cluster/admin-credentials", strings.NewReader(c.body))
		cluster.SignPeerCall(r, c.secret, []byte(c.body))
		rr := httptest.NewRecorder()
		h.ClusterCredentialsHandler("s")(rr, r)
		if _, secret := h.adminCredentials(); rr.Code != c.want || secret != "secret" {
			t.Errorf("%s: %d, want %d; the secret is now %q", name, rr.Code, c.want, secret)
		}
	}
}

// The copies of a deleted file go as well, and only when its record is gone. A
// delete marker removes nothing.
func TestDashboardDeleteRemovesTheOtherCopies(t *testing.T) {
	h, store := newTestAPI(t)
	tok := getToken(t, h)
	var reaped []string
	h.SetReplicaReaper(func(bucket, key, versionID string) {
		if _, err := store.GetObjectMeta(bucket, key); err == nil {
			t.Errorf("%s/%s is still recorded", bucket, key)
		}
		reaped = append(reaped, bucket+"/"+key+"@"+versionID)
	})
	for _, bucket := range []string{"b", "ver"} {
		if err := store.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetBucketVersioning("ver", "Enabled"); err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []string{"b", "ver"} {
		uploadAs(t, h, tok, bucket, "one", "x")
		uploadAs(t, h, tok, bucket, "two", "x")
		doRequest(h, "DELETE", "/buckets/"+bucket+"/objects/one", nil, tok)
		doRequest(h, "POST", "/buckets/"+bucket+"/bulk-delete", map[string][]string{"keys": {"two"}}, tok)
	}
	if got := strings.Join(reaped, " "); got != "b/one@ b/two@" {
		t.Errorf("removed elsewhere: %q", got)
	}
}

// A cluster secret that was the admin's password still opens the nodes.
func TestPasswordThatIsAlsoTheClusterSecret(t *testing.T) {
	for clusterSecret, want := range map[string]string{"secret": "the old secret key", "new-secret-key": "this secret key", "its own": ""} {
		h, _ := newTestAPI(t)
		h.SetClusterInfo("n1", func() map[string]string { return nil }, clusterSecret)
		rr := doRequest(h, "PUT", "/settings/credentials", map[string]string{"currentSecretKey": "secret", "newAccessKey": "admin", "newSecretKey": "new-secret-key"}, getToken(t, h))
		var out map[string]string
		if err := json.Unmarshal(rr.Body.Bytes(), &out); rr.Code != 200 || err != nil || (want == "") != (out["warning"] == "") || !strings.Contains(out["warning"], want) {
			t.Errorf("cluster secret %q: %d %v, want %q", clusterSecret, rr.Code, out, want)
		}
	}
}

func TestAnswerOfTheOwnerMayTakeLongerForALargeFile(t *testing.T) {
	if small, large := cluster.AnswerPatience(forwardPatience, 1<<20), cluster.AnswerPatience(forwardPatience, 20<<30); small != forwardPatience || large < time.Hour {
		t.Errorf("small %v, 20 GB %v", small, large)
	}
}

// TestForgedSessionsDoNotPushOutAcceptedOnes: a node cannot check the signature
// of a session another node issued, so anyone can send made-up tokens that are
// each refused once. Those refusals must not empty the cache of sessions a node
// accepted, or every real user loses the grace that keeps them signed in while
// the issuing node restarts.
func TestForgedSessionsDoNotPushOutAcceptedOnes(t *testing.T) {
	var p peerSessions
	now := time.Now()
	real := sha256.Sum256([]byte("real session"))
	p.put(real, peerSession{user: "alice", asked: now, accepted: now})
	for i := 0; i < 3*maxPeerSessions; i++ {
		p.put(sha256.Sum256([]byte(fmt.Sprintf("forged %d", i))), peerSession{asked: now})
	}
	if got := p.get(real); got.user != "alice" {
		t.Fatalf("accepted session was dropped by %d refusals", 3*maxPeerSessions)
	}
	if n := len(p.m); n > maxPeerSessions {
		t.Fatalf("cache grew to %d entries, want at most %d", n, maxPeerSessions)
	}
}

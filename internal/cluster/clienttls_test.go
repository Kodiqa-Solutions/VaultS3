package cluster

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/middleware"
)

// aws:SecureTransport on a forwarded request is the client's connection to
// the first node, not the hop between nodes, and only under the cluster
// secret (5.0.14 review).
func TestForwardedRequestsCarryTheClientsTransport(t *testing.T) {
	var got bool
	h := TrustForwardedClient("s3cr3t", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = middleware.SecureTransport(r)
	}))
	send := func(clientTLS, secret string, hopTLS bool) bool {
		r := httptest.NewRequest(http.MethodGet, "/b/k", nil)
		if hopTLS {
			r.TLS = &tls.ConnectionState{}
		}
		r.Header.Set(ClientIPHeader, "203.0.113.9")
		r.Header.Set(ClientTLSHeader, clientTLS)
		if secret != "" {
			r.Header.Set(clusterSecretHeader, secret)
		}
		got = false
		h.ServeHTTP(httptest.NewRecorder(), r)
		return got
	}
	if send("0", "s3cr3t", true) {
		t.Error("a plain-HTTP client forwarded over an HTTPS hop counted as TLS")
	}
	if !send("1", "s3cr3t", false) {
		t.Error("an HTTPS client forwarded over a plain hop counted as plain")
	}
	if send("1", "wrong", false) {
		t.Error("a client's own header was believed without the cluster secret")
	}

	// The forwarding side records what its inbound request was.
	in := httptest.NewRequest(http.MethodGet, "/b/k", nil)
	in = middleware.WithForwardedTLS(in, true)
	out := in.Clone(in.Context())
	out.RemoteAddr = "203.0.113.9:1234"
	markForwardedClient(out, "s3cr3t")
	if out.Header.Get(ClientTLSHeader) != "1" {
		t.Errorf("forwarded header %q, want 1", out.Header.Get(ClientTLSHeader))
	}
}

// A node adds the cluster secret to what it sends on for anybody. The next node
// must not take that for a call of the node itself.
func TestWhatWasSentOnIsNotACallOfANode(t *testing.T) {
	const secret = "s"
	own := httptest.NewRequest(http.MethodPost, "/cluster/x", nil)
	own.Header.Set(clusterSecretHeader, secret)
	if !FromPeer(own, secret) {
		t.Error("a node's own call is refused")
	}
	for name, prepare := range map[string]func(*http.Request){
		"sent on for a client": func(r *http.Request) { markForwardedClient(r, secret) },
		"sent on, no address": func(r *http.Request) {
			r.Header.Set(clusterSecretHeader, secret)
			r.Header.Set("X-VaultS3-Proxy", "node-2")
		},
		"wrong secret": func(r *http.Request) { r.Header.Set(clusterSecretHeader, "x") },
		"no secret":    func(*http.Request) {},
	} {
		r := httptest.NewRequest(http.MethodPost, "/cluster/x", nil)
		prepare(r)
		if FromPeer(r, secret) {
			t.Errorf("%s: taken for a node's own call", name)
		}
	}
	if FromPeer(httptest.NewRequest(http.MethodPost, "/cluster/x", nil), "") {
		t.Error("a cluster without a secret trusts everybody")
	}
}

// The client names the headers that tell a request sent on from a node's own in its
// Connection header, and the proxy drops what is named there.
func TestClientCannotDropTheMarksOfAForwardedRequest(t *testing.T) {
	const secret = "s"
	for _, named := range []string{"X-VaultS3-Proxy, X-VaultS3-Client-IP, X-VaultS3-Client-TLS", "x-vaults3-client-ip", "close, X-VaultS3-Proxy"} {
		var own bool
		var from string
		next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			own = FromPeer(r, secret)
			TrustForwardedClient(secret, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { from = r.RemoteAddr })).ServeHTTP(w, r)
		}))
		p := newTestProxy("n1", map[string]string{"n2": hostOf(t, next)}, NewHashRing(8), 1)
		p.node.cfg.Secret = secret
		r := httptest.NewRequest(http.MethodPost, "/cluster/x", nil)
		r.RemoteAddr = "192.0.2.7:1234"
		r.Header.Set("Connection", named)
		p.ForwardRequest(httptest.NewRecorder(), r, "n2")
		next.Close()
		if own || from != "192.0.2.7:0" {
			t.Errorf("Connection: %s: taken for a node's own call: %v, client address %q", named, own, from)
		}
	}
}

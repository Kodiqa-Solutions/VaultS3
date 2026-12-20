package cluster

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/middleware"
)

// ClientIPHeader carries the address of the client a forwarded request came
// from.
//
// A request is forwarded to the node that holds its object before anything
// checks who sent it, so the node that does check (the IP allow and block
// lists, a user's AllowedCIDRs, aws:SourceIp in a policy, the rate limiter, the
// audit trail) saw the forwarding node as the client. A client blocked by
// address got through whenever its request landed on a node that did not hold
// the object, and an allowlist that named only real clients refused every
// forwarded request.
//
// The header is only believed on a request that also carries the cluster
// secret, so a client cannot choose its own address by sending it.
const ClientIPHeader = "X-VaultS3-Client-IP"

// ClientTLSHeader carries whether the client's connection to the forwarding
// node was TLS ("1" or "0"), for aws:SecureTransport. Believed under the same
// proof as ClientIPHeader.
const ClientTLSHeader = "X-VaultS3-Client-TLS"

// markForwardedClient stamps an outbound forwarded request with the address
// the inbound one came from and the cluster secret that makes the receiving
// node trust it. out.RemoteAddr is the inbound peer: on a request that already
// came through TrustForwardedClient it has been replaced with the original
// client, so a second hop passes the same client along.
func markForwardedClient(out *http.Request, secret string) {
	out.Header.Del(ClientIPHeader)
	out.Header.Del(ClientTLSHeader)
	out.Header.Del(clusterSecretHeader)
	// The proxy drops every header the client names in Connection, and would drop
	// the ones set here and X-VaultS3-Proxy with them: the next node then took the
	// request for this node's own, and this node's address for the client's.
	out.Header.Del("Connection")
	if secret == "" {
		return
	}
	// Whether the client's connection was TLS: the receiving node sees only
	// the hop between the nodes. It is the same request object, so a second
	// hop passes on what the first recorded.
	tls := "0"
	if middleware.SecureTransport(out) {
		tls = "1"
	}
	out.Header.Set(ClientTLSHeader, tls)
	ip := hostOnly(out.RemoteAddr)
	if net.ParseIP(ip) == nil {
		return
	}
	out.Header.Set(ClientIPHeader, ip)
	out.Header.Set(clusterSecretHeader, secret)
}

// FromPeer reports a call another node makes itself, proven by the cluster secret.
//
// A node also attaches the secret to what it sends on for a client, before anybody
// has checked who that is. So a path one node does not know, because it runs an older
// version or has the feature off, is an object's to it, and would arrive at the next
// node as that node's own call: without any key, a client could have used every
// endpoint meant for nodes that way. What was sent on is never such a call.
//
// A node before 5.0.21 can be made to drop the headers looked at here, so an
// endpoint such a node does not know needs SignedByPeer.
func FromPeer(r *http.Request, secret string) bool {
	if IsProxied(r) || r.Header.Get(ClientIPHeader) != "" || r.Header.Get(ClientTLSHeader) != "" {
		return false
	}
	return secret != "" && hmac.Equal([]byte(r.Header.Get(clusterSecretHeader)), []byte(secret))
}

// peerCallHeader carries the signature of a call a node makes itself.
const peerCallHeader = "X-VaultS3-Peer-Call"

// peerCallAge is how old a signed call may be, the clocks' difference included.
const peerCallAge = 15 * time.Minute

func peerCallSignature(r *http.Request, secret, at string, body []byte) string {
	sum := sha256.Sum256(body)
	m := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(m, "peer call\x00%s\x00%s\x00%s\x00%x", r.Method, r.URL.Path, at, sum)
	return hex.EncodeToString(m.Sum(nil))
}

// SignPeerCall proves that a node makes this call itself. Unlike the secret, which
// any node adds to what it sends on for a client, the signature is never added on
// the way, by no version.
func SignPeerCall(r *http.Request, secret string, body []byte) {
	at := strconv.FormatInt(time.Now().Unix(), 10)
	r.Header.Set(clusterSecretHeader, secret)
	r.Header.Set(peerCallHeader, at+":"+peerCallSignature(r, secret, at, body))
}

// SignedByPeer reports a call signed with SignPeerCall.
func SignedByPeer(r *http.Request, secret string, body []byte) bool {
	if !FromPeer(r, secret) {
		return false
	}
	at, signature, _ := strings.Cut(r.Header.Get(peerCallHeader), ":")
	unix, err := strconv.ParseInt(at, 10, 64)
	if err != nil || time.Since(time.Unix(unix, 0)).Abs() > peerCallAge {
		return false
	}
	return hmac.Equal([]byte(signature), []byte(peerCallSignature(r, secret, at, body)))
}

// TrustForwardedClient wraps the S3 handler on a clustered node. A request a
// peer forwarded, proven by the cluster secret, has its RemoteAddr replaced with
// the client address the peer recorded, so every check downstream that reads
// RemoteAddr sees the real client. On any other request both headers are
// removed, so a client cannot claim an address of its own choosing.
func TrustForwardedClient(secret string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claimed := r.Header.Get(ClientIPHeader)
		claimedTLS := r.Header.Get(ClientTLSHeader)
		proof := r.Header.Get(clusterSecretHeader)
		if claimed != "" || claimedTLS != "" || proof != "" {
			r.Header.Del(ClientIPHeader)
			r.Header.Del(ClientTLSHeader)
			r.Header.Del(clusterSecretHeader)
			if secret != "" && proof != "" && hmac.Equal([]byte(proof), []byte(secret)) {
				if ip := net.ParseIP(claimed); ip != nil {
					r.RemoteAddr = net.JoinHostPort(ip.String(), "0")
				}
				if claimedTLS != "" {
					r = middleware.WithForwardedTLS(r, claimedTLS == "1")
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// hostOnly strips the port from a host:port pair, or returns it unchanged.
func hostOnly(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

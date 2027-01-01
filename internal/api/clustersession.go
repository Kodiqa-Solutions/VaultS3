package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/cluster"
)

// Console sessions on a cluster.
//
// Every node signs sessions with a random key of its own, so no other node knew
// them: behind a load balancer the next request was answered 401 and signed the
// user out, and a file another node is responsible for could not be uploaded,
// downloaded or deleted. A session now names the node that issued it, and a node
// that does not know it asks that one. The keys stay where they are, and a
// session ends everywhere once its node no longer accepts it.

const (
	// sessionFresh is how long an answer is used without asking again.
	sessionFresh = 15 * time.Second
	// sessionRefused is the same for a refusal, or no answer.
	sessionRefused = 3 * time.Second
	// sessionGrace is how long a session stays good while its node cannot be
	// asked, so that the restart of one node does not sign its users out.
	sessionGrace = 5 * time.Minute

	maxPeerSessions  = 2000
	maxSessionToken  = 8 << 10
	sessionAskPeriod = 3 * time.Second
)

// ForwardedConsoleHeader marks a dashboard request sent on by another node. With
// the console on a port of its own it arrives on the S3 port, where the same path
// is otherwise an object's.
const ForwardedConsoleHeader = "X-VaultS3-Console"

type peerSession struct {
	user     string    // "" for a refusal
	asked    time.Time // when its node last answered, or did not
	accepted time.Time // when its node last accepted it
}

type peerSessions struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]peerSession
}

func (p *peerSessions) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.m = nil
}

func (p *peerSessions) get(id [sha256.Size]byte) peerSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[id]
}

func (p *peerSessions) put(id [sha256.Size]byte, s peerSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[[sha256.Size]byte]peerSession{}
	}
	// A node cannot check the signature of another node's session, so anyone can
	// send made-up ones and each is refused once. When the cache is full,
	// refusals and sessions past their grace go first. A refusal never pushes out
	// a session a node accepted: emptying the cache for one used to sign every
	// real user out while their node was restarting.
	if len(p.m) >= maxPeerSessions {
		for k, old := range p.m {
			if old.user == "" || time.Since(old.accepted) > sessionGrace {
				delete(p.m, k)
			}
		}
	}
	if len(p.m) >= maxPeerSessions {
		if s.user == "" {
			return
		}
		p.m = map[[sha256.Size]byte]peerSession{}
	}
	p.m[id] = s
}

// newSession issues a console session that other nodes can ask this one about.
func (h *APIHandler) newSession(user string, ttl time.Duration) (string, error) {
	return h.jwtService().generate(user, ttl, h.clusterSelfID)
}

// forwardSession authorizes one file this node sends on to another.
func (h *APIHandler) forwardSession() (string, error) {
	return h.jwtService().issue(JWTClaims{Sub: "admin", Node: h.clusterSelfID, Forward: true}, 5*time.Minute)
}

// adminMark tells nodes that have the same admin credentials from others, without
// giving them away.
func (h *APIHandler) adminMark() string {
	accessKey, secretKey := h.adminCredentials()
	m := hmac.New(sha256.New, []byte(h.clusterSecret))
	m.Write([]byte("admin credentials\x00" + accessKey + "\x00" + secretKey))
	return hex.EncodeToString(m.Sum(nil))
}

// sessionUser returns the user a session token belongs to.
func (h *APIHandler) sessionUser(token string) (string, error) {
	claims, err := h.jwtService().Validate(token)
	if err == nil {
		return claims.Sub, nil
	}
	if user := h.peerSessionUser(token); user != "" {
		return user, nil
	}
	return "", err
}

// peerSessionUser asks the node a session names whether it issued it. The name is
// not proven at this point, and only picks one of the known nodes.
func (h *APIHandler) peerSessionUser(token string) string {
	if h.clusterNodeAddrs == nil || h.clusterSecret == "" || len(token) > maxSessionToken {
		return ""
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims JWTClaims
	if json.Unmarshal(raw, &claims) != nil || claims.Node == "" || claims.Node == h.clusterSelfID || time.Now().Unix() > claims.Exp {
		return ""
	}
	addr := h.clusterNodeAddrs()[claims.Node]
	if addr == "" {
		return ""
	}
	id := sha256.Sum256([]byte(token))
	known := h.peerSessions.get(id)
	if known.user != "" && time.Since(known.accepted) < sessionFresh {
		return known.user
	}
	graced := ""
	if known.user != "" && time.Since(known.accepted) < sessionGrace {
		graced = known.user
	}
	if time.Since(known.asked) < sessionRefused {
		return graced
	}
	user, err := h.askSession(addr, token)
	now := time.Now()
	switch {
	case err != nil: // no answer
		known.asked = now
		h.peerSessions.put(id, known)
		return graced
	case user == "":
		h.peerSessions.put(id, peerSession{asked: now})
		return ""
	}
	h.peerSessions.put(id, peerSession{user: user, asked: now, accepted: now})
	return user
}

type sessionAnswer struct {
	User    string `json:"user"`
	Admin   string `json:"admin,omitempty"` // adminMark, for an admin session
	Forward bool   `json:"forward,omitempty"`
}

// askSession returns the user of a session this address issued, "" if it did not,
// or an error when it gives no answer.
func (h *APIHandler) askSession(addr, token string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, h.clusterScheme()+"://"+addr+"/cluster/console-session", strings.NewReader(token))
	if err != nil {
		return "", err
	}
	cluster.SignPeerCall(req, h.clusterSecret, []byte(token))
	resp, err := cluster.InterNodeClient(sessionAskPeriod).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", errors.New(resp.Status)
	}
	var out sessionAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxSessionToken)).Decode(&out); err != nil {
		return "", err
	}
	if out.User == "admin" && !out.Forward && !hmac.Equal([]byte(out.Admin), []byte(h.adminMark())) {
		// It has missed a change of the admin password: whoever signed in there
		// may have used the old one.
		slog.Warn("refusing an admin session of a node with other admin credentials; change them there too", "address", addr)
		return "", nil
	}
	return out.User, nil
}

// readPeerCall returns the body of a call another node has signed, or answers it.
func readPeerCall(w http.ResponseWriter, r *http.Request, secret string) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 2*maxSessionToken))
	if err != nil {
		writeError(w, http.StatusBadRequest, "unreadable request")
		return nil, false
	}
	if !cluster.SignedByPeer(r, secret, body) {
		writeError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	return body, true
}

// ClusterConsoleSessionHandler answers another node whether this one issued a
// session, and to whom. It never asks on.
func (h *APIHandler) ClusterConsoleSessionHandler(secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := readPeerCall(w, r, secret)
		if !ok {
			return
		}
		claims, err := h.jwtService().Validate(string(token))
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		answer := sessionAnswer{User: claims.Sub, Forward: claims.Forward}
		if claims.Sub == "admin" {
			answer.Admin = h.adminMark()
		}
		writeJSON(w, http.StatusOK, answer)
	}
}

func (h *APIHandler) clusterScheme() string {
	if h.cfg != nil && h.cfg.Server.TLS.Enabled {
		return "https"
	}
	return "http"
}

// sendCredentials gives every other node the new admin credentials and returns
// those that did not take them. They used to stay on the node they were changed on:
// the others went on accepting the old password.
func (h *APIHandler) sendCredentials(accessKey, secretKey string) []string {
	if h.clusterNodeAddrs == nil || h.clusterSecret == "" {
		return nil
	}
	body, err := json.Marshal(clusterCredentials{AccessKey: accessKey, SecretKey: secretKey})
	if err != nil {
		return []string{err.Error()}
	}
	var mu sync.Mutex
	var missed []string
	var wg sync.WaitGroup
	for id, addr := range h.clusterNodeAddrs() {
		if id == h.clusterSelfID || addr == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := func() error {
				req, err := http.NewRequest(http.MethodPost, h.clusterScheme()+"://"+addr+"/cluster/admin-credentials", bytes.NewReader(body))
				if err != nil {
					return err
				}
				cluster.SignPeerCall(req, h.clusterSecret, body)
				resp, err := cluster.InterNodeClient(10 * time.Second).Do(req)
				if err != nil {
					return err
				}
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode != http.StatusOK {
					return errors.New(resp.Status)
				}
				return nil
			}()
			if err != nil {
				slog.Error("a node still has the old admin credentials; change them there too", "node", id, "error", err)
				mu.Lock()
				missed = append(missed, id)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Strings(missed)
	return missed
}

type clusterCredentials struct {
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
}

// ClusterCredentialsHandler takes admin credentials changed on another node.
func (h *APIHandler) ClusterCredentialsHandler(secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := readPeerCall(w, r, secret)
		if !ok {
			return
		}
		var c clusterCredentials
		if err := json.Unmarshal(body, &c); err != nil || c.AccessKey == "" || len(c.SecretKey) < minSecretKey {
			writeError(w, http.StatusBadRequest, "invalid credentials")
			return
		}
		h.authMu.Lock()
		defer h.authMu.Unlock()
		if err := h.setCredentials(c.AccessKey, c.SecretKey); err != nil {
			writeError(w, http.StatusInternalServerError, "could not save the new credentials")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"message": "ok"})
	}
}

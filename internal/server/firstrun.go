package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"strings"

	"github.com/Kodiqa-Solutions/VaultS3/internal/api"
	"github.com/Kodiqa-Solutions/VaultS3/internal/cluster"
	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/replication"
	"github.com/Kodiqa-Solutions/VaultS3/internal/s3"
)

// First-run credentials (issue #51).
//
// A server that is told no admin secret used to fall back to one printed in this
// repository, so anyone who downloaded the binary, started it and exposed port
// 9000 was running a server whose password is public. A warning in the log is
// not a control: the people most likely to miss it are exactly the people who
// never set a secret.
//
// So a server with nothing configured and nothing persisted now mints its own
// secret, stores it, and prints it once. Everything else is left alone: an
// explicitly configured secret is honoured, and a store that already holds
// credentials keeps them, which is what makes this safe to upgrade into.

// defaultAdminAccessKey is the access key a first run gets when none is set. It
// is not a secret, only a username, so a predictable one is fine and makes the
// docs match what people see.
const defaultAdminAccessKey = "vaults3-admin"

// publishedPlaceholderSecret is the value shipped in the sample config and the
// docs. It is not a password, and a server still running it deserves to be told
// so on every start.
const publishedPlaceholderSecret = "vaults3-secret-change-me"

// adminCredentialSource says where the credentials in use came from, so the
// caller can report a first run without repeating the decision.
type adminCredentialSource int

const (
	adminCredsFromConfig adminCredentialSource = iota
	adminCredsFromStore
	adminCredsGenerated
)

// resolveAdminCredentials decides the admin credentials for this start and
// applies them, in a fixed order of authority:
//
//  1. credentials already persisted in the metadata store, which is where a
//     change made through the dashboard lands and where a previous first run
//     saved what it generated;
//  2. whatever the config or environment sets;
//  3. a freshly generated secret, persisted so the next start reuses it.
func resolveAdminCredentials(cfg *config.Config, store *metadata.Store, auth *s3.Authenticator) (adminCredentialSource, error) {
	// An explicit override puts the configured credentials ahead of the saved
	// ones and saves them, so they stay in force even after the flag is removed.
	if cfg.Auth.OverrideStoredCredentials && cfg.Auth.AdminSecretKey != "" {
		if cfg.Auth.AdminAccessKey == "" {
			cfg.Auth.AdminAccessKey = defaultAdminAccessKey
		}
		if err := store.SetAdminCredentials(cfg.Auth.AdminAccessKey, cfg.Auth.AdminSecretKey); err != nil {
			return adminCredsFromConfig, fmt.Errorf("save overriding admin credentials: %w", err)
		}
		auth.UpdateAdminCredentials(cfg.Auth.AdminAccessKey, cfg.Auth.AdminSecretKey)
		slog.Warn("admin credentials replaced from the configuration (override_stored_credentials); " +
			"remove the setting once the new credentials are in place, or later dashboard changes are lost on restart")
		return adminCredsFromConfig, nil
	}
	if ak, sk, err := store.GetAdminCredentials(); err == nil && ak != "" && sk != "" {
		cfg.Auth.AdminAccessKey = ak
		cfg.Auth.AdminSecretKey = sk
		auth.UpdateAdminCredentials(ak, sk)
		return adminCredsFromStore, nil
	}

	if cfg.Auth.AdminSecretKey != "" {
		if cfg.Auth.AdminAccessKey == "" {
			cfg.Auth.AdminAccessKey = defaultAdminAccessKey
			auth.UpdateAdminCredentials(cfg.Auth.AdminAccessKey, cfg.Auth.AdminSecretKey)
		}
		return adminCredsFromConfig, nil
	}

	secret, err := randomSecret(24)
	if err != nil {
		return adminCredsFromConfig, fmt.Errorf("generate admin secret: %w", err)
	}
	if cfg.Auth.AdminAccessKey == "" {
		cfg.Auth.AdminAccessKey = defaultAdminAccessKey
	}
	cfg.Auth.AdminSecretKey = secret
	auth.UpdateAdminCredentials(cfg.Auth.AdminAccessKey, secret)
	// Persist before announcing it: a secret shown to an operator that the next
	// start would not accept is worse than no secret at all.
	if err := store.SetAdminCredentials(cfg.Auth.AdminAccessKey, secret); err != nil {
		return adminCredsFromConfig, fmt.Errorf("save generated admin credentials: %w", err)
	}
	return adminCredsGenerated, nil
}

// randomSecret returns n bytes of crypto/rand as hex.
func randomSecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// announceAdminCredentials prints the credentials a first run generated, once,
// where an operator will actually see them. They are not written again: from the
// next start they live only in the metadata store.
func announceAdminCredentials(accessKey, secretKey, dashboard string) {
	fmt.Printf(`
──────────────────────────────────────────────────────────────
 VaultS3 generated an admin secret for this new installation.
 It is shown once. Store it somewhere safe.

   Access key:  %s
   Secret key:  %s

   Dashboard:   %s

 Change it from the dashboard. To replace it from the environment,
 set VAULTS3_ACCESS_KEY, VAULTS3_SECRET_KEY and
 VAULTS3_ADMIN_CREDENTIALS_OVERRIDE=true for one start.
──────────────────────────────────────────────────────────────

`, accessKey, secretKey, dashboard)
}

// warnPlaceholderSecret complains about the sample secret from the docs.
func warnPlaceholderSecret(secret string) {
	if secret == publishedPlaceholderSecret {
		slog.Warn("this server is using the example admin secret from the VaultS3 documentation, which is public; " +
			"change it from the dashboard, or set VAULTS3_SECRET_KEY with VAULTS3_ADMIN_CREDENTIALS_OVERRIDE=true for one start")
	}
}

// displayHost turns a bind address into one someone can paste into a browser.
// A wildcard bind is what a server listens on, not somewhere a client can go,
// and printing "http://0.0.0.0:9000/dashboard/" as the first thing a new user
// sees invites them to try exactly that.
func displayHost(addr string) string {
	host, port, ok := splitHostPort(addr)
	if !ok {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		return "127.0.0.1:" + port
	}
	return addr
}

func splitHostPort(addr string) (host, port string, ok bool) {
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return "", "", false
	}
	return addr[:i], addr[i+1:], true
}

// resolveJWTSigningKey loads this installation's console signing key, creating
// and persisting one on first run.
//
// The key is random and independent of every credential. Deriving it from the
// admin secret, as this used to, meant the signing key was a function of a
// password: anyone who learned that password could mint a `sub=admin` session
// offline and never touch the login endpoint, and while the shipped default
// secret was public that was true of every default installation.
func resolveJWTSigningKey(store *metadata.Store) ([]byte, error) {
	key, err := store.GetJWTSigningKey()
	if err != nil {
		return nil, fmt.Errorf("read console signing key: %w", err)
	}
	if len(key) > 0 {
		return key, nil
	}
	key, err = api.NewRandomJWTKey()
	if err != nil {
		return nil, err
	}
	if err := store.SetJWTSigningKey(key); err != nil {
		return nil, fmt.Errorf("save console signing key: %w", err)
	}
	slog.Info("generated this installation's console signing key")
	return key, nil
}

// requireClusterSecret wraps an inter-node handler so it authenticates with the
// shared cluster secret. It fails closed when no secret is set, matching every
// other inter-node endpoint.
func (s *Server) requireClusterSecret(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		secret := s.cfg.Cluster.Secret
		if !cluster.FromPeer(r, secret) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// forwardedClient restores the client's own address on a request another node
// sent on, for IP rules, conditions, rate limits and the audit log.
func (s *Server) forwardedClient(next http.Handler) http.Handler {
	if s.clusterNode == nil {
		return next
	}
	return cluster.TrustForwardedClient(s.cfg.Cluster.Secret, next)
}

// consoleFromPeers serves the dashboard API on the S3 port to the other nodes
// only. For anybody else the path is that of an object in the bucket "api".
func (s *Server) consoleFromPeers(console, s3 http.Handler) http.Handler {
	console, s3 = s.forwardedClient(console), s.forwardedClient(s3)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := s.cfg.Cluster.Secret
		peer := secret != "" && hmac.Equal([]byte(r.Header.Get("X-Cluster-Secret")), []byte(secret))
		if peer && r.Header.Get(api.ForwardedConsoleHeader) != "" {
			console.ServeHTTP(w, r)
			return
		}
		r.Header.Del(api.ForwardedConsoleHeader) // or this node would send it on
		s3.ServeHTTP(w, r)
	})
}

// maxSyncRequestBody bounds a /_replication/sync request, a small JSON
// document naming a cursor and a batch size.
const maxSyncRequestBody = 64 << 10

// requireReplicationPeer guards /_replication/sync. A peer site pulls with the
// access key in its replication.peers entry, signed with SigV4 exactly as its
// object GETs are, so that is accepted here, and the answer then carries only
// the changes that key may list and read (s3:ListBucket on the bucket and
// s3:GetObject on the object). The cluster secret is accepted too, as before, and sees everything.
//
// Only the cluster secret was accepted from 4.4.56, which no peer ever sent:
// every active-active sync was refused with 403 and nothing replicated.
func (s *Server) requireReplicationPeer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cluster.FromPeer(r, s.cfg.Cluster.Secret) {
			next(w, r)
			return
		}
		if s.s3Auth == nil || r.Header.Get("Authorization") == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		identity, err := s.s3Auth.Authenticate(r)
		if err != nil {
			slog.Info("replication sync refused at authentication", "reason", err.Error())
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		host, _, splitErr := net.SplitHostPort(r.RemoteAddr)
		if splitErr != nil {
			host = r.RemoteAddr
		}
		if err := s.s3Auth.CheckIPAccess(identity, host); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		// The signature covers the body only through X-Amz-Content-Sha256, so
		// the body has to be checked against it here.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxSyncRequestBody+1))
		if err != nil || len(body) > maxSyncRequestBody {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(body)
		if !hmac.Equal([]byte(strings.ToLower(r.Header.Get("X-Amz-Content-Sha256"))), []byte(hex.EncodeToString(sum[:]))) {
			http.Error(w, "the body does not match its signed SHA-256", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		// The change log lists keys, so a change is shown only to a key that
		// may both list its bucket and read the object, as a ListObjects and
		// a GET would need. GetObject alone let a key that may read objects
		// by name, but not list the bucket, enumerate every key in it.
		// The same condition keys as an S3 request (aws:SecureTransport,
		// aws:UserAgent, ...), so a peer key whose Allow carries a condition
		// is judged as its GETs are. With aws:SourceIp alone, such an Allow
		// never applied and the peer received nothing.
		reqCtx := s3.RequestConditionContext(r)
		reqCtx["aws:SourceIp"] = host
		// s3:prefix is taken from the query of an S3 listing. Here the
		// caller's own query would choose it, so a key allowed to list only
		// home/alice/ could send ?prefix=home/alice/x and see every key.
		// Each change is judged as a listing of exactly its own key.
		delete(reqCtx, "s3:prefix")
		mayList := func(bucket, prefix string) bool {
			list := maps.Clone(reqCtx)
			list["s3:prefix"] = prefix
			return s.s3Auth.AuthorizeWithContext(identity, "s3:ListBucket", "arn:aws:s3:::"+bucket, list) == nil
		}
		may := func(bucket, key string) bool {
			// A listing under the key itself or under any of its folders
			// ("", "home/", "home/alice/") would show the key, so any of
			// them that the key may list is enough: AWS's home-folder policy
			// allows s3:prefix equal to "home/alice/" exactly.
			listable := mayList(bucket, key)
			for i := 0; !listable && i <= len(key); i++ {
				if i == 0 || key[i-1] == '/' {
					listable = mayList(bucket, key[:i])
				}
			}
			if !listable {
				return false
			}
			return s.s3Auth.AuthorizeWithContext(identity, "s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key, maps.Clone(reqCtx)) == nil
		}
		next(w, replication.WithSyncReader(r, may))
	}
}

// metricsHandler serves Prometheus metrics, withholding the per-bucket series
// from anonymous callers.
//
// The per-bucket labels carry bucket names, object counts, sizes and quotas,
// which is exactly the inventory the S3 API protects behind ListBuckets. An
// operator who scrapes from a trusted network can keep the old behaviour by
// setting metrics.public_bucket_labels.
func (s *Server) metricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Metrics.PublicBucketLabels || s.metricsCallerIsTrusted(r) {
			s.metrics.ServeHTTP(w, r)
			return
		}
		rec := &bucketLabelFilter{ResponseWriter: w}
		s.metrics.ServeHTTP(rec, r)
		rec.flush()
	})
}

// metricsCallerIsTrusted reports whether the scrape carries the cluster secret,
// which is how a monitoring sidecar inside the deployment identifies itself.
func (s *Server) metricsCallerIsTrusted(r *http.Request) bool {
	return cluster.FromPeer(r, s.cfg.Cluster.Secret)
}

// bucketLabelFilter buffers the metrics body and drops the per-bucket series.
type bucketLabelFilter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (f *bucketLabelFilter) Write(p []byte) (int, error) { return f.buf.Write(p) }

func (f *bucketLabelFilter) flush() {
	for _, line := range strings.Split(f.buf.String(), "\n") {
		if strings.Contains(line, "bucket=\"") {
			continue
		}
		f.ResponseWriter.Write([]byte(line + "\n"))
	}
}

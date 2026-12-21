package api

import (
	"crypto/hmac"
	"errors"
	"log/slog"
	"net/http"
	"strings"
)

type settingsResponse struct {
	Server struct {
		Address             string `json:"address"`
		Port                int    `json:"port"`
		Domain              string `json:"domain,omitempty"`
		ShutdownTimeoutSecs int    `json:"shutdownTimeoutSecs"`
		IdleTimeoutSecs     int    `json:"idleTimeoutSecs"`
		SendTimeoutSecs     int    `json:"sendTimeoutSecs"` // 0: no limit
		TLSEnabled          bool   `json:"tlsEnabled"`
	} `json:"server"`
	Storage struct {
		DataDir               string `json:"dataDir"`
		MetadataDir           string `json:"metadataDir"`
		UsageScanIntervalSecs int    `json:"usageScanIntervalSecs"`
	} `json:"storage"`
	Features struct {
		Encryption          bool `json:"encryption"`
		Compression         bool `json:"compression"`
		AccessLog           bool `json:"accessLog"`
		RateLimit           bool `json:"rateLimit"`
		Replication         bool `json:"replication"`
		Scanner             bool `json:"scanner"`
		Tiering             bool `json:"tiering"`
		Backup              bool `json:"backup"`
		OIDC                bool `json:"oidc"`
		Lambda              bool `json:"lambda"`
		Vector              bool `json:"vector"`
		Erasure             bool `json:"erasure"`
		Cluster             bool `json:"cluster"`
		Packing             bool `json:"packing"`
		PerBucketEncryption bool `json:"perBucketEncryption"`
		ExternalAuth        bool `json:"externalAuth"`
		NotifyBackends      bool `json:"notifyBackends"`
		Debug               bool `json:"debug"`
	} `json:"features"`
	Lifecycle struct {
		ScanIntervalSecs   int `json:"scanIntervalSecs"`
		AuditRetentionDays int `json:"auditRetentionDays"`
	} `json:"lifecycle"`
	RateLimit struct {
		RequestsPerSec float64 `json:"requestsPerSec"`
		BurstSize      int     `json:"burstSize"`
		PerKeyRPS      float64 `json:"perKeyRps"`
		PerKeyBurst    int     `json:"perKeyBurst"`
	} `json:"rateLimit,omitempty"`
	Memory struct {
		MaxSearchEntries int `json:"maxSearchEntries"`
		GoMemLimitMB     int `json:"goMemLimitMb,omitempty"`
	} `json:"memory"`
}

func (h *APIHandler) handleSettings(w http.ResponseWriter, _ *http.Request) {
	var resp settingsResponse

	resp.Server.Address = h.cfg.Server.Address
	resp.Server.Port = h.cfg.Server.Port
	resp.Server.Domain = h.cfg.Server.Domain
	resp.Server.ShutdownTimeoutSecs = h.cfg.Server.ShutdownTimeoutSecs
	resp.Server.IdleTimeoutSecs = h.cfg.Server.EffectiveIdleTimeoutSecs()
	resp.Server.SendTimeoutSecs = h.cfg.Server.EffectiveSendTimeoutSecs()
	resp.Server.TLSEnabled = h.cfg.Server.TLS.Enabled

	resp.Storage.DataDir = h.cfg.Storage.DataDir
	resp.Storage.MetadataDir = h.cfg.Storage.MetadataDir
	resp.Storage.UsageScanIntervalSecs = h.cfg.Storage.UsageScanIntervalSecs

	resp.Features.Encryption = h.cfg.Encryption.Enabled
	resp.Features.PerBucketEncryption = h.cfg.Encryption.PerBucket
	resp.Features.Compression = h.cfg.Compression.Enabled
	resp.Features.Packing = h.cfg.Packing.Enabled
	resp.Features.AccessLog = h.cfg.Logging.Enabled
	resp.Features.RateLimit = h.cfg.RateLimit.Enabled
	resp.Features.Replication = h.cfg.Replication.Enabled
	resp.Features.Scanner = h.cfg.Scanner.Enabled
	resp.Features.Tiering = h.cfg.Tiering.Enabled
	resp.Features.Backup = h.cfg.Backup.Enabled
	resp.Features.OIDC = h.cfg.OIDC.Enabled
	resp.Features.Lambda = h.cfg.Lambda.Enabled
	resp.Features.Vector = h.cfg.Vector.Enabled
	resp.Features.Erasure = h.cfg.Erasure.Enabled
	resp.Features.Cluster = h.cfg.Cluster.Enabled
	resp.Features.ExternalAuth = h.cfg.ExternalAuth.Enabled
	resp.Features.Debug = h.cfg.Debug
	// Per-bucket webhooks need no config, so this reports only the server wide
	// event backends.
	n := h.cfg.Notifications
	resp.Features.NotifyBackends = n.Kafka.Enabled || n.NATS.Enabled || n.Redis.Enabled ||
		n.AMQP.Enabled || n.Postgres.Enabled || n.Elasticsearch.Enabled

	resp.Lifecycle.ScanIntervalSecs = h.cfg.Lifecycle.ScanIntervalSecs
	resp.Lifecycle.AuditRetentionDays = h.cfg.Security.AuditRetentionDays

	if h.cfg.RateLimit.Enabled {
		resp.RateLimit.RequestsPerSec = h.cfg.RateLimit.RequestsPerSec
		resp.RateLimit.BurstSize = h.cfg.RateLimit.BurstSize
		resp.RateLimit.PerKeyRPS = h.cfg.RateLimit.PerKeyRPS
		resp.RateLimit.PerKeyBurst = h.cfg.RateLimit.PerKeyBurst
	}

	resp.Memory.MaxSearchEntries = h.cfg.Memory.MaxSearchEntries
	resp.Memory.GoMemLimitMB = h.cfg.Memory.GoMemLimitMB

	writeJSON(w, http.StatusOK, resp)
}

type changeCredentialsRequest struct {
	CurrentSecretKey string `json:"currentSecretKey"`
	NewAccessKey     string `json:"newAccessKey"`
	NewSecretKey     string `json:"newSecretKey"`
}

func (h *APIHandler) handleChangeCredentials(w http.ResponseWriter, r *http.Request) {
	var req changeCredentialsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.NewAccessKey == "" || req.NewSecretKey == "" {
		writeError(w, http.StatusBadRequest, "new access key and secret key are required")
		return
	}

	if len(req.NewSecretKey) < minSecretKey {
		writeError(w, http.StatusBadRequest, "secret key must be at least 8 characters")
		return
	}

	err := func() error {
		// The whole change runs under the credential lock, so two changes cannot
		// interleave and a login never sees half of one.
		h.authMu.Lock()
		defer h.authMu.Unlock()
		if !hmac.Equal([]byte(req.CurrentSecretKey), []byte(h.cfg.Auth.AdminSecretKey)) {
			return errWrongSecret
		}
		return h.setCredentials(req.NewAccessKey, req.NewSecretKey)
	}()
	if errors.Is(err, errWrongSecret) {
		writeError(w, http.StatusForbidden, errWrongSecret.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not save the new credentials, nothing was changed")
		return
	}
	answer := map[string]string{"message": "credentials updated successfully"}
	var warnings []string
	if missed := h.sendCredentials(req.NewAccessKey, req.NewSecretKey); len(missed) > 0 {
		warnings = append(warnings, "These nodes did not take the change and still accept the old credentials: "+strings.Join(missed, ", ")+". Change them there too.")
	}
	if h.clusterSecret != "" && (req.CurrentSecretKey == h.clusterSecret || req.NewSecretKey == h.clusterSecret) {
		warnings = append(warnings, "The cluster secret is the same as "+map[bool]string{true: "this", false: "the old"}[req.NewSecretKey == h.clusterSecret]+
			" secret key, and whoever knows it controls the nodes. Give the cluster a secret of its own.")
	}
	if len(warnings) > 0 {
		answer["warning"] = strings.Join(warnings, " ")
	}
	writeJSON(w, http.StatusOK, answer)
}

var errWrongSecret = errors.New("current secret key is incorrect")

// minSecretKey is the shortest admin secret key the dashboard accepts.
const minSecretKey = 8

// setCredentials makes this node use new admin credentials and ends its console
// sessions. Call it with authMu held.
func (h *APIHandler) setCredentials(accessKey, secretKey string) error {
	// Persist first. A failed write used to be ignored and the change reported
	// as done, so the old password came back on the next restart while the
	// operator believed it was gone. Nothing in memory changes until the new
	// pair is on disk.
	if h.store != nil {
		if err := h.store.SetAdminCredentials(accessKey, secretKey); err != nil {
			slog.Error("could not persist the new admin credentials", "error", err)
			return err
		}
	}

	// Update in-memory config
	h.cfg.Auth.AdminAccessKey = accessKey
	h.cfg.Auth.AdminSecretKey = secretKey

	// Update S3 authenticator so SigV4 auth uses new credentials
	if h.s3Auth != nil {
		h.s3Auth.UpdateAdminCredentials(accessKey, secretKey)
	}

	// Rotate the console signing key so sessions issued under the old password
	// stop working, which is what changing a password is supposed to do. The new
	// key is random rather than derived from the new secret: a key derived from a
	// credential is forgeable by anyone who learns that credential.
	if key, err := NewRandomJWTKey(); err == nil {
		h.jwt = NewJWTService(key)
		if h.jwtKeyStore != nil {
			if err := h.jwtKeyStore.SetJWTSigningKey(key); err != nil {
				slog.Error("could not persist the rotated console signing key, sessions will not survive a restart", "error", err)
			}
		}
	} else {
		slog.Error("could not rotate the console signing key", "error", err)
	}
	h.peerSessions.clear()
	return nil
}

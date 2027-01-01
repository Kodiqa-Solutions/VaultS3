package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	s3auth "github.com/Kodiqa-Solutions/VaultS3/internal/s3"
)

// The global blocklist refuses even the admin key on the S3 path, but the
// console only checked it for non-admin sessions, so a blocked address could
// guess the admin password at the login endpoint and then use every admin
// route.
func TestGlobalBlocklistAppliesToConsoleLoginAndAdmin(t *testing.T) {
	h, store := newTestAPI(t)
	ak, sk := h.adminCredentials()
	h.SetS3Authenticator(s3auth.NewAuthenticator(ak, sk, store, nil, []string{"203.0.113.0/24"}))
	tok, err := h.jwt.Generate("admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	send := func(method, path, body, token, remote string) int {
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.RemoteAddr = remote
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	login := `{"accessKey":"` + ak + `","secretKey":"` + sk + `"}`

	if code := send("POST", "/auth/login", login, "", "203.0.113.9:5555"); code != http.StatusForbidden {
		t.Fatalf("login from a blocked address: %d, want 403", code)
	}
	if code := send("GET", "/iam/users", "", tok, "203.0.113.9:5555"); code != http.StatusForbidden {
		t.Fatalf("admin route from a blocked address: %d, want 403", code)
	}
	if code := send("GET", "/auth/oidc/config", "", "", "203.0.113.9:5555"); code != http.StatusForbidden {
		t.Fatalf("OIDC endpoint from a blocked address: %d, want 403", code)
	}

	// Everyone else keeps working, the admin included.
	if code := send("POST", "/auth/login", login, "", "198.51.100.4:5555"); code != http.StatusOK {
		t.Fatalf("login from an allowed address: %d, want 200", code)
	}
	if code := send("GET", "/iam/users", "", tok, "198.51.100.4:5555"); code != http.StatusOK {
		t.Fatalf("admin route from an allowed address: %d, want 200", code)
	}
}

// The admin stays exempt from the global allowlist, as on the S3 path, so an
// allowlist that leaves out the operator's own address does not lock them out
// of the dashboard.
func TestGlobalAllowlistStillExemptsConsoleAdmin(t *testing.T) {
	h, store := newTestAPI(t)
	ak, sk := h.adminCredentials()
	h.SetS3Authenticator(s3auth.NewAuthenticator(ak, sk, store, []string{"10.0.0.0/8"}, nil))
	tok, err := h.jwt.Generate("admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/iam/users", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.RemoteAddr = "198.51.100.4:5555"
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin outside the allowlist: %d, want 200 as before", rr.Code)
	}
}

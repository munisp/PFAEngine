package main

// Route-auth tests (remediation wave): identity-svc fails closed on every
// route except POST /v1/login; verified token claims pass.

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

const authzSecret = "identity-test-signing-secret-0123"

func authzMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/login", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func authzToken(t *testing.T, email, tenant string) string {
	t.Helper()
	svc := authn.NewService(authzSecret)
	if _, err := svc.CreateAccount(tenant, email, "pw", authn.RoleTenantAdmin); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.Login(email, "pw", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestUnauthenticatedProtectedRouteRejected(t *testing.T) {
	h := secure(authn.NewVerifier(authzSecret), false, authzMux())

	req := httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
}

func TestValidClaimsPass(t *testing.T) {
	h := secure(authn.NewVerifier(authzSecret), false, authzMux())

	req := httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("Authorization", "Bearer "+authzToken(t, "admin@pfa.ng", "t1"))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
}

func TestLoginStaysAnonymous(t *testing.T) {
	h := secure(authn.NewVerifier(authzSecret), false, authzMux())

	req := httptest.NewRequest("POST", "/v1/login", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200 (public allowlist)", rr.Code)
	}
}

func TestMalformedTokenRejected(t *testing.T) {
	h := secure(authn.NewVerifier(authzSecret), false, authzMux())

	req := httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("Authorization", "Bearer garbage")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
}

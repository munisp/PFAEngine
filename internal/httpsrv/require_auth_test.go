package httpsrv

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

const testSigningSecret = "test-signing-secret-0123456789"

func tokenFor(t *testing.T, email, tenant string, roles ...authn.Role) string {
	t.Helper()
	svc := authn.NewService(testSigningSecret)
	if _, err := svc.CreateAccount(tenant, email, "pw", roles...); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.Login(email, "pw", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// claimsHandler records the claims it observed and answers 200.
func claimsHandler(got **authn.Claims) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = authn.ClaimsOf(r)
		w.WriteHeader(http.StatusOK)
	})
}

func TestRequireAuthRejectsWithoutToken(t *testing.T) {
	var got *authn.Claims
	h := RequireAuth(authn.NewVerifier(testSigningSecret), false, nil)(claimsHandler(&got))

	// No token at all -> 401 UNAUTHORIZED.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/members", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", rr.Code)
	}
	if got != nil {
		t.Fatal("handler must not run on rejection")
	}

	// Malformed Authorization -> 401.
	rr = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/members", nil)
	req.Header.Set("Authorization", "Basic abc")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("malformed status = %d, want 401", rr.Code)
	}

	// Garbage token -> 401.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/members", nil)
	req.Header.Set("Authorization", "Bearer garbage.token")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("bad-token status = %d, want 401", rr.Code)
	}
}

func TestRequireAuthPassesVerifiedClaims(t *testing.T) {
	var got *authn.Claims
	h := RequireAuth(authn.NewVerifier(testSigningSecret), false, nil)(claimsHandler(&got))
	req := httptest.NewRequest("GET", "/api/v1/members", nil)
	req.Header.Set("Authorization", "Bearer "+tokenFor(t, "ops@pfa.ng", "t1", authn.RoleOps))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if got == nil || got.Actor != "ops@pfa.ng" || got.TenantID != "t1" || !got.HasStaffRole() {
		t.Fatalf("claims = %+v", got)
	}
}

func TestRequireAuthDevModeHeaderBridge(t *testing.T) {
	var got *authn.Claims
	h := RequireAuth(authn.NewVerifier(testSigningSecret), true, nil)(claimsHandler(&got))
	req := httptest.NewRequest("GET", "/api/v1/x", nil)
	req.Header.Set("X-Actor", "ops-ada")
	req.Header.Set("X-Actor-Role", "STAFF")
	req.Header.Set("X-Approver-2", "grace")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if got == nil || got.Actor != "ops-ada" || got.Approver2 != "grace" || !got.HasStaffRole() {
		t.Fatalf("dev claims = %+v", got)
	}

	// Dev mode still rejects a malformed token (never silently trusted).
	rr = httptest.NewRecorder()
	bad := httptest.NewRequest("GET", "/api/v1/x", nil)
	bad.Header.Set("Authorization", "Bearer nope")
	h.ServeHTTP(rr, bad)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("dev bad-token status = %d, want 401", rr.Code)
	}
}

func TestRequireAuthPublicAllowlist(t *testing.T) {
	var got *authn.Claims
	isPublic := func(r *http.Request) bool { return r.URL.Path == "/api/v1/ussd/callback" }
	h := RequireAuth(authn.NewVerifier(testSigningSecret), false, isPublic)(claimsHandler(&got))

	// Public route passes anonymously in strict mode.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/ussd/callback", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("public status = %d, want 200", rr.Code)
	}
	if got != nil {
		t.Fatalf("public route must carry no claims, got %+v", got)
	}

	// Non-public route still 401s in strict mode.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/members", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("strict status = %d, want 401", rr.Code)
	}
}

func TestSecretFromEnvFailClosed(t *testing.T) {
	t.Setenv("PFA_TEST_SECRET", "")
	if _, err := SecretFromEnv("PFA_TEST_SECRET", "dev", false); err == nil {
		t.Fatal("strict mode without secret must error (fail-closed boot)")
	}
	if v, err := SecretFromEnv("PFA_TEST_SECRET", "dev", true); err != nil || v != "dev" {
		t.Fatalf("dev mode fallback = %q, %v", v, err)
	}
	t.Setenv("PFA_TEST_SECRET", "real-secret")
	if v, err := SecretFromEnv("PFA_TEST_SECRET", "dev", false); err != nil || v != "real-secret" {
		t.Fatalf("explicit secret = %q, %v", v, err)
	}
}

func TestDevModeEnabledDefaultStrict(t *testing.T) {
	t.Setenv("AUTH_DEV_MODE", "")
	if DevModeEnabled() {
		t.Fatal("unset AUTH_DEV_MODE must be strict")
	}
	t.Setenv("AUTH_DEV_MODE", "true")
	if !DevModeEnabled() {
		t.Fatal("AUTH_DEV_MODE=true must enable dev mode")
	}
	t.Setenv("AUTH_DEV_MODE", "1")
	if DevModeEnabled() {
		t.Fatal("only literal 'true' enables dev mode")
	}
}

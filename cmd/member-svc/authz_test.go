package main

// Strict-mode (AUTH_DEV_MODE unset) authorisation tests: identity comes
// only from verified bearer-token claims; forged identity headers are
// ignored, and the public allowlist stays anonymous.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/pricing"
)

// strictDeps returns dev-mode-OFF deps (strict verified-claims mode).
func strictDeps() *deps {
	d := newTestDeps()
	d.devMode = false
	return d
}

func loginToken(t *testing.T, d *deps, email, tenant string, roles ...authn.Role) string {
	t.Helper()
	if _, err := d.authn.CreateAccount(tenant, email, "s3cret", roles...); err != nil {
		t.Fatal(err)
	}
	tok, err := d.authn.Login(email, "s3cret", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func strictReq(t *testing.T, h http.Handler, method, path, tenant, token string, hdrs map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body *strings.Reader
	if method == http.MethodPut || method == http.MethodPost {
		body = strings.NewReader(`{"tier_code":"GROWTH","effective_from":"2025-01-01"}`)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set(httpsrv.TenantHeader, tenant)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestStrictModeRejectsAnonymous(t *testing.T) {
	d := strictDeps()
	h := d.handler()

	// No token at all -> 401.
	rr := strictReq(t, h, http.MethodGet, "/api/v1/members/prs-1/balance", "t1", "", nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", rr.Code)
	}

	// Forged staff headers without a token must NOT authenticate.
	rr = strictReq(t, h, http.MethodPut, "/api/v1/pricing/plan", "t1", "",
		map[string]string{"X-Actor-Role": "ADMIN", "X-Actor": "mallory"})
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("forged-header status = %d, want 401", rr.Code)
	}

	// Garbage token -> 401.
	rr = strictReq(t, h, http.MethodGet, "/api/v1/members/prs-1/balance", "t1", "garbage", nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("bad-token status = %d, want 401", rr.Code)
	}
}

func TestStrictModePublicAllowlist(t *testing.T) {
	d := strictDeps()
	h := d.handler()
	// eKYC health is on the public allowlist: passes without a token.
	rr := strictReq(t, h, http.MethodGet, "/api/v1/ekyc/health", "t1", "", nil)
	if rr.Code == http.StatusUnauthorized {
		t.Fatalf("public route rejected: %d (%s)", rr.Code, rr.Body.String())
	}
	// USSD vendor callback is public (vendor sends no credentials).
	rr = strictReq(t, h, http.MethodPost, "/api/v1/ussd/callback", "t1", "", nil)
	if rr.Code == http.StatusUnauthorized {
		t.Fatalf("ussd callback rejected: %d", rr.Code)
	}
}

func TestStrictModeStaffRoleFromClaims(t *testing.T) {
	d := strictDeps()
	d.pricing = pricing.NewEngine()
	h := d.handler()

	// A MEMBER token must not pass the staff gate.
	memberTok := loginToken(t, d, "member@pfa.ng", "t1", authn.RoleMember)
	rr := strictReq(t, h, http.MethodPut, "/api/v1/pricing/plan", "t1", memberTok, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member role status = %d, want 403 (%s)", rr.Code, rr.Body.String())
	}

	// An OPS token passes — role comes from the verified claims, not headers.
	opsTok := loginToken(t, d, "ops@pfa.ng", "t1", authn.RoleOps)
	rr = strictReq(t, h, http.MethodPut, "/api/v1/pricing/plan", "t1", opsTok, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("ops role status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}

	// A forged X-Actor-Role header cannot upgrade a MEMBER token.
	rr = strictReq(t, h, http.MethodPut, "/api/v1/pricing/plan", "t1", memberTok,
		map[string]string{"X-Actor-Role": "ADMIN"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("forged role header status = %d, want 403", rr.Code)
	}
}

func TestStrictModeAuditExportDualControl(t *testing.T) {
	d := strictDeps()
	h := d.handler()
	ada := loginToken(t, d, "ada@pfa.ng", "t1", authn.RoleCompliance)
	grace := loginToken(t, d, "grace@pfa.ng", "t1", authn.RoleAuditor)

	// No second approver -> 403 dual control.
	rr := strictReq(t, h, http.MethodGet, "/api/v1/audit/export?tenant=t1", "t1", ada, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("single approver status = %d, want 403", rr.Code)
	}
	// Second approver presents their own token in X-Approver-2 -> 200.
	rr = strictReq(t, h, http.MethodGet, "/api/v1/audit/export?tenant=t1", "t1", ada,
		map[string]string{"X-Approver-2": grace})
	if rr.Code != http.StatusOK {
		t.Fatalf("dual token status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	// A plaintext (non-token) second approver is not accepted in strict mode.
	rr = strictReq(t, h, http.MethodGet, "/api/v1/audit/export?tenant=t1", "t1", ada,
		map[string]string{"X-Approver-2": "grace"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("plaintext approver2 status = %d, want 403", rr.Code)
	}
}

func TestDevModeHeaderBridgeStillWorks(t *testing.T) {
	// newTestDeps runs devMode=true: the legacy header flow (X-Actor,
	// X-Actor-Role, X-Approver-*) keeps local dev/tests/e2e working.
	d := newTestDeps()
	d.pricing = pricing.NewEngine()
	h := d.handler()
	rr := strictReq(t, h, http.MethodPut, "/api/v1/pricing/plan", "t1", "",
		map[string]string{"X-Actor-Role": "STAFF", "X-Actor": "dev-ops"})
	if rr.Code != http.StatusOK {
		t.Fatalf("dev bridge status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	rr = strictReq(t, h, http.MethodPut, "/api/v1/pricing/plan", "t1", "",
		map[string]string{"X-Actor-Role": "MEMBER"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("dev bridge member status = %d, want 403", rr.Code)
	}
}

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

const edgeSecret = "test-signing-secret-0123456789"

func edgeToken(t *testing.T, email, tenant string, roles ...authn.Role) string {
	t.Helper()
	svc := authn.NewService(edgeSecret)
	if _, err := svc.CreateAccount(tenant, email, "pw", roles...); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.Login(email, "pw", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// capture records the identity headers the upstream sees.
func captureUpstream() (http.Handler, func() http.Header) {
	var got http.Header
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	})
	return h, func() http.Header { return got }
}

func TestEdgeStripsForgedIdentityHeaders(t *testing.T) {
	up, got := captureUpstream()
	h := edgeAuth(authn.NewVerifier(edgeSecret), false)(up)

	req := httptest.NewRequest("GET", "/api/v1/members/prs-1/balance", nil)
	req.Header.Set("X-Tenant-ID", "evil-tenant")
	req.Header.Set("X-Actor", "mallory")
	req.Header.Set("X-Actor-Role", "ADMIN")
	req.Header.Set("X-Approver-1", "mallory")
	req.Header.Set("X-Approver-2", "mallory2")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	hdr := got()
	for _, name := range identityHeaders {
		if v := hdr.Get(name); v != "" {
			t.Fatalf("forged %s reached upstream: %q", name, v)
		}
	}
}

func TestEdgeRewritesIdentityFromVerifiedToken(t *testing.T) {
	up, got := captureUpstream()
	h := edgeAuth(authn.NewVerifier(edgeSecret), false)(up)

	tok := edgeToken(t, "ada@pfa.ng", "t1", authn.RoleOps)
	approver2 := edgeToken(t, "grace@pfa.ng", "t1", authn.RoleCompliance)

	req := httptest.NewRequest("GET", "/api/v1/audit/export", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Tenant-ID", "forged-tenant") // must be replaced
	req.Header.Set("X-Actor", "forged-actor")
	req.Header.Set("X-Approver-2", approver2) // valid token: rewritten to actor
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	hdr := got()
	if hdr.Get("X-Tenant-ID") != "t1" {
		t.Fatalf("X-Tenant-ID = %q, want t1 (from claims)", hdr.Get("X-Tenant-ID"))
	}
	if hdr.Get("X-Actor") != "ada@pfa.ng" || hdr.Get("X-Approver-1") != "ada@pfa.ng" {
		t.Fatalf("actor headers = %q / %q", hdr.Get("X-Actor"), hdr.Get("X-Approver-1"))
	}
	if hdr.Get("X-Actor-Role") != string(authn.RoleOps) {
		t.Fatalf("X-Actor-Role = %q", hdr.Get("X-Actor-Role"))
	}
	if hdr.Get("X-Approver-2") != approver2 {
		t.Fatalf("X-Approver-2 = %q, want the verified token forwarded unchanged", hdr.Get("X-Approver-2"))
	}
}

func TestEdgeInvalidTokenForwardsWithoutIdentity(t *testing.T) {
	up, got := captureUpstream()
	h := edgeAuth(authn.NewVerifier(edgeSecret), false)(up)

	req := httptest.NewRequest("GET", "/api/v1/members", nil)
	req.Header.Set("Authorization", "Bearer garbage")
	req.Header.Set("X-Actor", "mallory")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	hdr := got()
	if hdr.Get("X-Actor") != "" || hdr.Get("X-Tenant-ID") != "" {
		t.Fatalf("identity leaked on invalid token: %v", hdr)
	}
}

func TestEdgePublicPathStripsButForwards(t *testing.T) {
	up, got := captureUpstream()
	h := edgeAuth(authn.NewVerifier(edgeSecret), false)(up)

	req := httptest.NewRequest("POST", "/v1/webhooks", nil)
	req.Header.Set("X-Actor", "vendor-spoof")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("public route status = %d", rr.Code)
	}
	if hdr := got(); hdr.Get("X-Actor") != "" {
		t.Fatalf("public route received spoofed identity: %q", hdr.Get("X-Actor"))
	}
}

func TestEdgeDevModePassesHeadersThrough(t *testing.T) {
	up, got := captureUpstream()
	h := edgeAuth(authn.NewVerifier(edgeSecret), true)(up)

	req := httptest.NewRequest("GET", "/api/v1/members", nil)
	req.Header.Set("X-Tenant-ID", "demo")
	req.Header.Set("X-Actor", "dev-ops")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	hdr := got()
	if hdr.Get("X-Tenant-ID") != "demo" || hdr.Get("X-Actor") != "dev-ops" {
		t.Fatalf("dev mode must preserve header flow: %v", hdr)
	}
}

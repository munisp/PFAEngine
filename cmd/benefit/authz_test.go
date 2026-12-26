package main

// Wave 21: classification table + middleware behavior tests for the
// benefit Permify choke point (authz.go).

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/permify"
)

func TestPermifyRouteClassification(t *testing.T) {
	bc := func(id string) permify.EntityRef { return permify.EntityRef{Type: "benefit_claim", ID: id} }
	cases := []struct {
		method, path string
		perm         string
		ent          permify.EntityRef
		class        permify.Class
		ok           bool
	}{
		{"POST", "/v1/claims", "review", bc("claims"), permify.ClassRead, true},
		{"POST", "/v1/claims/clm-1/decision", "approve", bc("clm-1"), permify.ClassApprove, true},
		{"POST", "/v1/claims/clm-1/pencom-decision", "approve", bc("clm-1"), permify.ClassApprove, true},
		{"POST", "/v1/claims/clm-1/instruct-payment", "payout", bc("clm-1"), permify.ClassMoveMoney, true},
		{"POST", "/v1/claims/clm-1/confirm-paid", "payout", bc("clm-1"), permify.ClassMoveMoney, true},
		{"POST", "/v1/death-claims", "review", bc("death-claims"), permify.ClassRead, true},
		{"GET", "/v1/death-claims", "read", bc("death-claims"), permify.ClassRead, true},
		{"GET", "/v1/death-claims/dc-1", "read", bc("dc-1"), permify.ClassRead, true},
		{"POST", "/v1/death-claims/dc-1/verify-docs", "review", bc("dc-1"), permify.ClassRead, true},
		{"POST", "/v1/death-claims/dc-1/approve", "approve", bc("dc-1"), permify.ClassApprove, true},
		{"POST", "/v1/death-claims/dc-1/pencom-submit", "review", bc("dc-1"), permify.ClassRead, true},
		{"POST", "/v1/death-claims/dc-1/pencom-decision", "approve", bc("dc-1"), permify.ClassApprove, true},
		// NOT classified: member self-service read stays claim-based.
		{"GET", "/v1/claims/clm-1", "", permify.EntityRef{}, permify.ClassRead, false},
		// Unknown shapes.
		{"POST", "/v1/claims/clm-1/bogus", "", permify.EntityRef{}, permify.ClassRead, false},
		{"DELETE", "/v1/death-claims/dc-1", "", permify.EntityRef{}, permify.ClassRead, false},
		{"GET", "/healthz", "", permify.EntityRef{}, permify.ClassRead, false},
	}
	for _, c := range cases {
		perm, ent, class, ok := permifyRoute(c.method, c.path)
		if ok != c.ok {
			t.Errorf("%s %s: ok = %v, want %v", c.method, c.path, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if perm != c.perm || ent != c.ent || class != c.class {
			t.Errorf("%s %s = (%s, %v, %v), want (%s, %v, %v)",
				c.method, c.path, perm, ent, class, c.perm, c.ent, c.class)
		}
	}
}

// denyAuthorizer scripts a clean Permify denial.
type denyAuthorizer struct{}

func (denyAuthorizer) Authorize(_ context.Context, _ *authn.Claims, _ string, _ permify.EntityRef, _ permify.Class, _ map[string]any) permify.Decision {
	return permify.Decision{Allowed: false, Source: "permify"}
}

// errAuthorizer scripts a policy-plane outage.
type errAuthorizer struct{}

var errPlaneDown = errors.New("permify unreachable")

func (errAuthorizer) Authorize(_ context.Context, _ *authn.Claims, _ string, _ permify.EntityRef, _ permify.Class, _ map[string]any) permify.Decision {
	return permify.Decision{Allowed: false, Source: "permify-failclosed", Err: errPlaneDown}
}

func staffReq(method, path string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	claims := &authn.Claims{Subject: "ada@pfa.ng", Actor: "ada@pfa.ng", TenantID: "demo", Roles: []authn.Role{authn.RoleOps}}
	return r.WithContext(authn.WithClaims(r.Context(), claims))
}

func TestAuthzPassthroughWhenUnconfigured(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// ModeInProcess (PERMIFY_URL unset selection) is a byte-for-byte
	// passthrough even for a classified route.
	h := authzMiddleware(permify.InProcessAuthorizer{}, permify.ModeInProcess, next)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, staffReq("POST", "/v1/claims/clm-1/instruct-payment"))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("inprocess passthrough status = %d, want 204", rr.Code)
	}
}

func TestAuthzShadowNeverBlocks(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := authzMiddleware(denyAuthorizer{}, permify.ModeShadow, next)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, staffReq("POST", "/v1/claims/clm-1/decision"))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("shadow must never block; status = %d", rr.Code)
	}
}

func TestAuthzEnforceDenyAndFailClosed(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// Clean denial on an approve route -> 403.
	h := authzMiddleware(denyAuthorizer{}, permify.ModeEnforce, next)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, staffReq("POST", "/v1/claims/clm-1/decision"))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("enforce deny status = %d, want 403", rr.Code)
	}
	// Policy-plane error on a move-money class -> 503 AUTHZ_UNAVAILABLE.
	h = authzMiddleware(errAuthorizer{}, permify.ModeEnforce, next)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, staffReq("POST", "/v1/claims/clm-1/instruct-payment"))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("enforce fail-closed status = %d, want 503", rr.Code)
	}
}

func TestAuthzMemberClaimReadUnclassified(t *testing.T) {
	// GET /v1/claims/{id} is member-facing: even in enforce mode with a
	// denying plane it must pass through to the claim-based OwnsRSA
	// check in the handler.
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := authzMiddleware(denyAuthorizer{}, permify.ModeEnforce, next)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, staffReq("GET", "/v1/claims/clm-1"))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("member claim read must stay unclassified; status = %d", rr.Code)
	}
}

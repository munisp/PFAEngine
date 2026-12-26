package main

// Wave 21: classification table + middleware behavior tests for the
// employer-portal Permify choke point (authz.go).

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
	cases := []struct {
		method, path string
		perm         string
		ent          permify.EntityRef
		class        permify.Class
		ok           bool
	}{
		{"POST", "/v1/employers/emp-1/penalties/settle", "post", permify.EntityRef{Type: "ledger_journal", ID: "emp-1"}, permify.ClassSettle, true},
		{"POST", "/v1/employers/emp-1/pcc/applications/pcc-9/review", "manage", permify.EntityRef{Type: "employer", ID: "emp-1"}, permify.ClassApprove, true},
		{"POST", "/v1/employers/emp-1/group-life/pol-2/verify", "manage", permify.EntityRef{Type: "employer", ID: "emp-1"}, permify.ClassApprove, true},
		// Not classified: reads, other mutations, malformed shapes.
		{"GET", "/v1/employers/emp-1/penalties/settlements", "", permify.EntityRef{}, permify.ClassRead, false},
		{"GET", "/v1/employers/emp-1/compliance", "", permify.EntityRef{}, permify.ClassRead, false},
		{"POST", "/v1/employers", "", permify.EntityRef{}, permify.ClassRead, false},
		{"POST", "/v1/employers/emp-1/approve", "", permify.EntityRef{}, permify.ClassRead, false},
		{"POST", "/v1/employers/emp-1/remittance-file", "", permify.EntityRef{}, permify.ClassRead, false},
		{"POST", "/v1/employers/emp-1/pcc/applications/pcc-9/submit", "", permify.EntityRef{}, permify.ClassRead, false},
		{"GET", "/v1/employers/emp-1/penalties/settle", "", permify.EntityRef{}, permify.ClassRead, false},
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

func (denyAuthorizer) Authorize(_ context.Context, _ *authn.Claims, perm string, ent permify.EntityRef, _ permify.Class, _ map[string]any) permify.Decision {
	return permify.Decision{Allowed: false, Source: "permify"}
}

// errAuthorizer scripts a policy-plane outage.
type errAuthorizer struct{}

func (errAuthorizer) Authorize(_ context.Context, _ *authn.Claims, _ string, _ permify.EntityRef, _ permify.Class, _ map[string]any) permify.Decision {
	return permify.Decision{Allowed: false, Source: "permify-failclosed", Err: errPlaneDown}
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	return rr
}

func TestAuthzPassthroughWhenUnconfigured(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// ModeInProcess (PERMIFY_URL unset selection) is a byte-for-byte
	// passthrough even for a classified route.
	h := authzMiddleware(permify.InProcessAuthorizer{}, permify.ModeInProcess, next)
	req := httptest.NewRequest("POST", "/v1/employers/emp-1/penalties/settle", nil)
	req.Header.Set("X-Actor", "ada@pfa.ng")
	if rr := serve(h, req); rr.Code != http.StatusNoContent {
		t.Fatalf("inprocess passthrough status = %d, want 204", rr.Code)
	}
	// Empty mode (unwired) is also a passthrough.
	h = authzMiddleware(nil, "", next)
	if rr := serve(h, req); rr.Code != http.StatusNoContent {
		t.Fatalf("nil authorizer passthrough status = %d, want 204", rr.Code)
	}
}

func TestAuthzShadowNeverBlocks(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	deny := denyAuthorizer{}
	h := authzMiddleware(deny, permify.ModeShadow, next)
	req := httptest.NewRequest("POST", "/v1/employers/emp-1/pcc/applications/pcc-9/review", nil)
	req.Header.Set("X-Actor", "ada@pfa.ng")
	if rr := serve(h, req); rr.Code != http.StatusNoContent {
		t.Fatalf("shadow must never block; status = %d", rr.Code)
	}
}

func TestAuthzEnforceDenyAndFailClosed(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	req := func() *http.Request {
		r := httptest.NewRequest("POST", "/v1/employers/emp-1/penalties/settle", nil)
		r.Header.Set("X-Actor", "ada@pfa.ng")
		return r
	}
	// Clean denial -> 403.
	h := authzMiddleware(denyAuthorizer{}, permify.ModeEnforce, next)
	if rr := serve(h, req()); rr.Code != http.StatusForbidden {
		t.Fatalf("enforce deny status = %d, want 403", rr.Code)
	}
	// Policy-plane error on a fail-closed class -> 503 AUTHZ_UNAVAILABLE.
	h = authzMiddleware(errAuthorizer{}, permify.ModeEnforce, next)
	if rr := serve(h, req()); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("enforce fail-closed status = %d, want 503", rr.Code)
	}
}

func TestAuthzAnonymousPassthrough(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := authzMiddleware(denyAuthorizer{}, permify.ModeEnforce, next)
	// No X-Actor and no claims: the middleware cannot attribute a
	// subject and passes through (the handlers apply their own gates).
	req := httptest.NewRequest("POST", "/v1/employers/emp-1/penalties/settle", nil)
	if rr := serve(h, req); rr.Code != http.StatusNoContent {
		t.Fatalf("anonymous passthrough status = %d, want 204", rr.Code)
	}
}

var errPlaneDown = errors.New("permify unreachable")

package main

// Per-pack Permify maker-checker tests for the claimsfast payout route
// (POST /api/v1/claimsfast/complete). Wave 21 classified it against the
// FAMILY entity benefit_claim:claimsfast in the middleware while the
// Syncer wrote creator tuples PER PACK (benefit_claim:cf-NNNNNN), so the
// creator set-exclusion could never fire. The check now lives in the
// claimsComplete handler (claimsfastPayoutGate), resolving the pack via
// the same tenant+RSA lookup Complete uses.
//
// Fake Permify pattern mirrors internal/permify/permify_test.go: an
// httptest server whose allow map keys "entityType:entityID|permission".

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/claimsfast"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/permify"
)

// fakePermifyServer serves /permissions/check decisions from allow
// (entity|permission → decision) and accepts relationship writes.
func fakePermifyServer(t *testing.T, allow map[string]bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/permissions/check"):
			var body struct {
				Entity struct {
					Type string `json:"type"`
					ID   string `json:"id"`
				} `json:"entity"`
				Permission string `json:"permission"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode check body: %v", err)
			}
			if allow[body.Entity.Type+":"+body.Entity.ID+"|"+body.Permission] {
				fmt.Fprint(w, `{"can":"CHECK_RESULT_ALLOWED"}`)
			} else {
				fmt.Fprint(w, `{"can":"CHECK_RESULT_DENIED"}`)
			}
		case strings.HasSuffix(r.URL.Path, "/relationships/write"),
			strings.HasSuffix(r.URL.Path, "/relationships/delete"):
			fmt.Fprint(w, `{"snap_token":"tok"}`)
		default:
			http.Error(w, "no route", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// claimsfastPermifyDeps returns dev-mode deps wired to the fake Permify
// in the given mode, with the claimsfast engine initialised.
func claimsfastPermifyDeps(t *testing.T, mode string, allow map[string]bool) *deps {
	t.Helper()
	d := newTestDeps()
	d.claimsfast = claimsfast.NewEngine()
	d.authz = permify.NewPermifyAuthorizer(permify.New(fakePermifyServer(t, allow).URL))
	d.authzMode = mode
	return d
}

func claimsfastReq(t *testing.T, h http.Handler, method, path, body, actor string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
		req.Header.Set("X-Actor-Role", "OPS")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func openClaimsPack(t *testing.T, h http.Handler, actor, rsa string) {
	t.Helper()
	rr := claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/packs",
		fmt.Sprintf(`{"rsa_id":%q}`, rsa), actor)
	if rr.Code != http.StatusCreated {
		t.Fatalf("pack open status = %d, want 201 (%s)", rr.Code, rr.Body.String())
	}
}

// (a) Enforce mode: the pack creator is DENIED completing their own pack
// via the creator set-exclusion (fake Permify denies the per-pack payout
// check), and the denial must come BEFORE any item is marked done.
func TestClaimsfastCompleteEnforceDeniesCreator(t *testing.T) {
	// review on the family entity allowed so pack OPEN passes the
	// middleware; the per-pack payout check is denied.
	d := claimsfastPermifyDeps(t, permify.ModeEnforce, map[string]bool{
		"benefit_claim:claimsfast|review": true,
	})
	h := d.handler()
	openClaimsPack(t, h, "ada", "rsa-1")

	rr := claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/complete",
		`{"rsa_id":"rsa-1","item":"KYC"}`, "ada")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("creator complete status = %d, want 403 (%s)", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "FORBIDDEN") || !strings.Contains(rr.Body.String(), "benefit_claim:cf-000001") {
		t.Fatalf("creator denial body = %s, want FORBIDDEN naming benefit_claim:cf-000001", rr.Body.String())
	}
	pack, ok := d.claimsfast.Get("t1", "rsa-1")
	if !ok {
		t.Fatal("pack missing after denied complete")
	}
	for _, it := range pack.Items {
		if it.Done {
			t.Fatalf("item %s marked done despite enforced denial", it.Key)
		}
	}
}

// (b) Enforce mode: a non-creator role-holder is ALLOWED through to the
// business layer. The fake allows ONLY the per-pack entity — this also
// proves the middleware no longer double-checks /complete against the
// family entity benefit_claim:claimsfast (that check would deny here).
func TestClaimsfastCompleteEnforceAllowsNonCreator(t *testing.T) {
	d := claimsfastPermifyDeps(t, permify.ModeEnforce, map[string]bool{
		"benefit_claim:claimsfast|review": true,
		"benefit_claim:cf-000001|payout":  true,
	})
	h := d.handler()
	openClaimsPack(t, h, "ada", "rsa-1")

	rr := claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/complete",
		`{"rsa_id":"rsa-1","item":"KYC"}`, "grace")
	if rr.Code != http.StatusOK {
		t.Fatalf("non-creator complete status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	pack, _ := d.claimsfast.Get("t1", "rsa-1")
	for _, it := range pack.Items {
		if it.Key == "KYC" && !it.Done {
			t.Fatal("KYC item not marked done for allowed complete")
		}
	}
}

// (c) Shadow mode NEVER blocks: the fake denies everything, yet pack
// open and complete both proceed (divergences are only logged).
func TestClaimsfastCompleteShadowNeverBlocks(t *testing.T) {
	d := claimsfastPermifyDeps(t, permify.ModeShadow, map[string]bool{})
	h := d.handler()
	openClaimsPack(t, h, "ada", "rsa-1")

	rr := claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/complete",
		`{"rsa_id":"rsa-1","item":"KYC"}`, "ada")
	if rr.Code != http.StatusOK {
		t.Fatalf("shadow complete status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
}

// (d) Enforce mode FAILS CLOSED when the pack cannot be resolved (no
// pack for the RSA): the move-money class never proceeds when the policy
// resource cannot be named. The gate must fire BEFORE Complete's own
// 422 CLAIMS_REJECTED.
func TestClaimsfastCompleteEnforceUnresolvablePackFailsClosed(t *testing.T) {
	d := claimsfastPermifyDeps(t, permify.ModeEnforce, map[string]bool{})
	h := d.handler()
	rr := claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/complete",
		`{"rsa_id":"rsa-ghost","item":"KYC"}`, "ada")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("unresolvable pack status = %d, want 403 (%s)", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "FORBIDDEN") {
		t.Fatalf("unresolvable pack body = %s, want FORBIDDEN", rr.Body.String())
	}
}

// (e) PERMIFY_URL unset (inprocess): the gate is a passthrough — zero
// behavior change. Complete works with a pack and still 422s without.
func TestClaimsfastCompletePermifyUnsetPassthrough(t *testing.T) {
	d := newTestDeps()
	d.claimsfast = claimsfast.NewEngine()
	// d.authz == nil, d.authzMode == "": Phase 0 (PERMIFY_URL unset).
	h := d.handler()
	openClaimsPack(t, h, "ada", "rsa-1")

	rr := claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/complete",
		`{"rsa_id":"rsa-1","item":"KYC"}`, "ada")
	if rr.Code != http.StatusOK {
		t.Fatalf("passthrough complete status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	rr = claimsfastReq(t, h, http.MethodPost, "/api/v1/claimsfast/complete",
		`{"rsa_id":"rsa-ghost","item":"KYC"}`, "ada")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("passthrough unknown pack status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
}

// Classifier contract: /complete is NOT middleware-classified (the pack
// ID lives in the body, so the per-pack check runs in the handler);
// pack create/list stay family-level review/read (no per-pack ID exists
// at open time; list is family-wide).
func TestPermifyRouteClaimsfastClassification(t *testing.T) {
	if _, _, _, ok := permifyRoute(http.MethodPost, "/api/v1/claimsfast/complete"); ok {
		t.Fatal("/claimsfast/complete must NOT be middleware-classified (per-pack check is in the handler)")
	}
	perm, ent, class, ok := permifyRoute(http.MethodPost, "/api/v1/claimsfast/packs")
	if !ok || perm != "review" || ent != (permify.EntityRef{Type: "benefit_claim", ID: "claimsfast"}) || class != permify.ClassRead {
		t.Fatalf("POST /claimsfast/packs = %q %v %v %t", perm, ent, class, ok)
	}
	perm, ent, class, ok = permifyRoute(http.MethodGet, "/api/v1/claimsfast/packs")
	if !ok || perm != "read" || ent != (permify.EntityRef{Type: "benefit_claim", ID: "claimsfast"}) || class != permify.ClassRead {
		t.Fatalf("GET /claimsfast/packs = %q %v %v %t", perm, ent, class, ok)
	}
}

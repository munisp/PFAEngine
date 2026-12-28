package main

// # --- Wave 33 Track 5: PENSION-SCORE CREDIT PASSPORT ---
// Route coverage for the pension-score surface: member consent lifecycle
// (grant/list/revoke, OwnsRSA gate), the member's own score with
// explanation lines, and the B2B partner pull (API-key fail-closed:
// 503 when CREDITSCORE_PARTNER_KEYS unset, 401 on bad key, 403
// CONSENT_REQUIRED without consent, 403 CONSENT_SCOPE_EXCEEDED on scope
// escalation). The engine internals are unit-tested in
// internal/creditscore; these tests pin the HTTP wiring. Hermetic:
// in-memory ledger + engine, dev-mode identity headers.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/creditscore"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// creditScoreTestDeps builds deps with a wired in-memory engine and two
// posted contributions for rsa-1 (so the member is scorable).
func creditScoreTestDeps(t *testing.T) (*deps, *creditscore.Engine) {
	t.Helper()
	d := newTestDeps()
	eng := d.wireCreditScore(nil) // nil *store.DB -> in-memory mode
	creditScorePost(t, d, "rsa-1", 100_000_00)
	creditScorePost(t, d, "rsa-1", 100_000_00)
	return d, eng
}

// creditScorePost appends one contribution credit to member-rsa:{rsaID}
// on the in-memory ledger (same posting shape as the upload money path).
func creditScorePost(t *testing.T, d *deps, rsaID string, amount money.Kobo) {
	t.Helper()
	cash := "cash:test-clearing"
	if err := d.ledger.OpenAccount(ledger.Account{ID: cash, TenantID: "t1", Type: ledger.Asset}); err != nil && err != ledger.ErrAccountExist {
		t.Fatal(err)
	}
	if err := d.ledger.OpenAccount(ledger.Account{ID: rsaAccount(rsaID), TenantID: "t1", Type: ledger.Liability}); err != nil && err != ledger.ErrAccountExist {
		t.Fatal(err)
	}
	ref := fmt.Sprintf("contrib:t1|emp|%s|%d", rsaID, amount)
	if d.ledger.HasReference(ref) {
		ref += "|2"
	}
	if _, err := d.ledger.Post("t1", "contribution 2026-02", ref, []ledger.Posting{
		{AccountID: cash, Debit: amount},
		{AccountID: rsaAccount(rsaID), Credit: amount},
	}); err != nil {
		t.Fatal(err)
	}
}

// creditScoreHandler builds the track's routes on a test-local mux (the
// central apiRoutes rows in main.go are the lead's integration edit)
// behind the SAME middleware chain d.handler() uses, minus Permify.
func (d *deps) creditScoreHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/credit-score/consents", d.creditScoreGrantConsent)
	mux.HandleFunc("GET /api/v1/credit-score/consents", d.creditScoreListConsents)
	mux.HandleFunc("POST /api/v1/credit-score/consents/{id}/revoke", d.creditScoreRevokeConsent)
	mux.HandleFunc("GET /api/v1/credit-score/mine", d.creditScoreMine)
	mux.HandleFunc("GET /api/v1/partner/credit-score/{rsaID}", d.creditScorePartnerPull)
	var h http.Handler = mux
	h = httpsrv.Tenant(h)
	h = httpsrv.RequireAuth(d.authn, d.devMode, memberPublicPath)(h)
	return h
}

// doCreditScore issues a member request with dev identity headers
// (devMode reifies them; X-Actor == rsaID satisfies OwnsRSA).
func doCreditScore(t *testing.T, h http.Handler, method, path, actor, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// doPartnerPull issues a partner request against the pull route on a
// test-local mux behind the tenant middleware only — the partner route
// is mounted public (memberPublicPath, lead's integration edit) because
// partners hold API keys, not bearer tokens; the handler authenticates
// them itself. The bearer-auth chain is exercised for the member routes
// via creditScoreHandler.
func doPartnerPull(t *testing.T, d *deps, path, partner, key string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/partner/credit-score/{rsaID}", d.creditScorePartnerPull)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if partner != "" {
		req.Header.Set("X-Partner-Id", partner)
	}
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	rr := httptest.NewRecorder()
	httpsrv.Tenant(mux).ServeHTTP(rr, req)
	return rr
}

func TestCreditScoreMemberLifecycle(t *testing.T) {
	d, _ := creditScoreTestDeps(t)
	h := d.creditScoreHandler()

	// Another member cannot touch rsa-1's consent surface.
	if rr := doCreditScore(t, h, http.MethodPost, "/api/v1/credit-score/consents", "rsa-2",
		`{"rsa_id":"rsa-1","partner":"partnerA","scope":"score_only","ttl_days":30}`); rr.Code != http.StatusForbidden {
		t.Fatalf("foreign grant = %d, want 403", rr.Code)
	}

	// Grant (member self-service).
	rr := doCreditScore(t, h, http.MethodPost, "/api/v1/credit-score/consents", "rsa-1",
		`{"rsa_id":"rsa-1","partner":"partnerA","scope":"score_plus_history","ttl_days":90}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("grant = %d: %s", rr.Code, rr.Body.String())
	}
	var grantOut struct {
		Consent creditscore.Consent `json:"consent"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &grantOut); err != nil {
		t.Fatal(err)
	}
	cid := grantOut.Consent.ID
	if cid == "" || grantOut.Consent.Status != creditscore.ConsentGranted {
		t.Fatalf("grant body = %+v", grantOut)
	}

	// Bad TTL rejected at the boundary.
	if rr := doCreditScore(t, h, http.MethodPost, "/api/v1/credit-score/consents", "rsa-1",
		`{"rsa_id":"rsa-1","partner":"partnerA","scope":"score_only","ttl_days":400}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("ttl 400 = %d, want 400", rr.Code)
	}

	// List own consents.
	rr = doCreditScore(t, h, http.MethodGet, "/api/v1/credit-score/consents?rsa_id=rsa-1", "rsa-1", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), cid) {
		t.Fatalf("list = %d: %s", rr.Code, rr.Body.String())
	}
	// ...but not someone else's.
	if rr := doCreditScore(t, h, http.MethodGet, "/api/v1/credit-score/consents?rsa_id=rsa-1", "rsa-2", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("foreign list = %d, want 403", rr.Code)
	}

	// Own score with explanation lines.
	rr = doCreditScore(t, h, http.MethodGet, "/api/v1/credit-score/mine?rsa_id=rsa-1", "rsa-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("mine = %d: %s", rr.Code, rr.Body.String())
	}
	var mine struct {
		Score       int      `json:"score"`
		Band        string   `json:"band"`
		Explanation []string `json:"explanation"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &mine); err != nil {
		t.Fatal(err)
	}
	if mine.Score < 300 || mine.Score > 900 || mine.Band == "" || len(mine.Explanation) != 8 {
		t.Fatalf("mine = %+v", mine)
	}
	// A member with no contribution history scores 404 NO_HISTORY.
	if rr := doCreditScore(t, h, http.MethodGet, "/api/v1/credit-score/mine?rsa_id=rsa-ghost", "rsa-ghost", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("ghost mine = %d, want 404", rr.Code)
	}

	// Revoke (foreign revoke rejected first).
	if rr := doCreditScore(t, h, http.MethodPost, "/api/v1/credit-score/consents/"+cid+"/revoke", "rsa-2", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("foreign revoke = %d, want 403", rr.Code)
	}
	rr = doCreditScore(t, h, http.MethodPost, "/api/v1/credit-score/consents/"+cid+"/revoke", "rsa-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("revoke = %d: %s", rr.Code, rr.Body.String())
	}
	var revOut struct {
		Consent creditscore.Consent `json:"consent"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &revOut); err != nil {
		t.Fatal(err)
	}
	if revOut.Consent.Status != creditscore.ConsentRevoked || revOut.Consent.RevokedAt == nil {
		t.Fatalf("revoked = %+v", revOut.Consent)
	}
	if rr := doCreditScore(t, h, http.MethodPost, "/api/v1/credit-score/consents/cc-nope/revoke", "rsa-1", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown revoke = %d, want 404", rr.Code)
	}
}

func TestCreditScorePartnerPull(t *testing.T) {
	d, eng := creditScoreTestDeps(t)
	ctx := httptest.NewRequest(http.MethodGet, "/", nil).Context()
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", creditscore.ScopeScoreOnly, 30, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerB", creditscore.ScopeScorePlusHistory, 30, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// Fail-closed: partner keys unset -> 503 PARTNER_AUTH_UNSET.
	t.Setenv("CREDITSCORE_PARTNER_KEYS", "")
	if rr := doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1", "partnerA", "keyA"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unset keys = %d, want 503", rr.Code)
	}
	var env httpsrv.ErrorBody
	t.Setenv("CREDITSCORE_PARTNER_KEYS", "partnerA:keyA,partnerB:keyB")

	// Bad key -> 401; unknown partner -> 401. (Keys never logged.)
	if rr := doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1", "partnerA", "wrong"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("bad key = %d, want 401", rr.Code)
	}
	if rr := doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1", "partnerZ", "keyA"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unknown partner = %d, want 401", rr.Code)
	}

	// score_only consent: score served, no history.
	rr := doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1", "partnerA", "keyA")
	if rr.Code != http.StatusOK {
		t.Fatalf("pull = %d: %s", rr.Code, rr.Body.String())
	}
	var pull struct {
		Score   int      `json:"score"`
		Band    string   `json:"band"`
		History []string `json:"history"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &pull); err != nil {
		t.Fatal(err)
	}
	if pull.Score < 300 || pull.Band == "" || pull.History != nil {
		t.Fatalf("score_only pull = %+v", pull)
	}

	// Scope escalation under a score_only consent -> 403.
	if rr := doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1?scope=score_plus_history", "partnerA", "keyA"); rr.Code != http.StatusForbidden {
		t.Fatalf("scope escalation = %d, want 403", rr.Code)
	}
	// score_plus_history consent serves the monthly history lines.
	rr = doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1?scope=score_plus_history", "partnerB", "keyB")
	if rr.Code != http.StatusOK {
		t.Fatalf("history pull = %d: %s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &pull); err != nil {
		t.Fatal(err)
	}
	if len(pull.History) == 0 {
		t.Fatal("score_plus_history pull without history lines")
	}

	// No consent for this partner -> 403 CONSENT_REQUIRED.
	t.Setenv("CREDITSCORE_PARTNER_KEYS", "partnerA:keyA,partnerB:keyB,partnerC:keyC")
	rr = doPartnerPull(t, d, "/api/v1/partner/credit-score/rsa-1", "partnerC", "keyC")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("unconsented pull = %d, want 403", rr.Code)
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Code != "CONSENT_REQUIRED" {
		t.Fatalf("code = %q, want CONSENT_REQUIRED", env.Code)
	}

	// Pull audit rows exist for the authorised pulls (NDPA accountability).
	if got := len(eng.Pulls("t1")); got != 2 {
		t.Fatalf("pull audit rows = %d, want 2", got)
	}
}

func TestCreditScoreUnconfiguredFailsClosed(t *testing.T) {
	d := newTestDeps()
	creditScoreMu.Lock()
	saved := creditScoreEngine
	creditScoreEngine = nil
	creditScoreMu.Unlock()
	defer func() {
		creditScoreMu.Lock()
		creditScoreEngine = saved
		creditScoreMu.Unlock()
	}()
	rr := doCreditScore(t, d.creditScoreHandler(), http.MethodGet, "/api/v1/credit-score/mine?rsa_id=rsa-1", "rsa-1", "")
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured = %d, want 503", rr.Code)
	}
}

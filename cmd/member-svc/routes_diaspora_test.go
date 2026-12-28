package main

// # --- Wave 33 Track 4: diaspora remittance rail ---
// Hermetic HTTP wiring tests for routes_diaspora.go: staff gating, the
// sponsor lifecycle, member consent (OwnsRSA), FX fail-closed, the full
// quote -> INITIATED -> HMAC-webhook -> SETTLED -> refund flow against a
// real in-memory ledger, schedules, and fx-status. The engine logic is
// unit-tested exhaustively in internal/diaspora — these tests pin the
// HTTP surface (handlers are invoked directly; the lead wires the
// apiRoutes rows).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/diaspora"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tenancy"
)

var diasporaStaffClaims = &authn.Claims{
	Subject: "ops@pfa", Actor: "ops@pfa", TenantID: "t1",
	Roles: []authn.Role{authn.RoleOps},
}

var diasporaMemberClaims = &authn.Claims{
	Subject: "RSA-001", Actor: "RSA-001", TenantID: "t1",
	Roles:  []authn.Role{authn.RoleMember},
	RSAIDs: []string{"RSA-001"},
}

// diasporaTestDeps wires the rail in-memory with the deterministic
// NON-PRODUCTION static FX provider.
func diasporaTestDeps(t *testing.T) *deps {
	t.Helper()
	t.Setenv("DIASPORA_FX_STATIC", "USD:1500000000,GBP:1900000000")
	t.Setenv("DIASPORA_FUNDING_WEBHOOK_SECRET", "test-webhook-secret")
	d := newTestDeps()
	d.wireDiaspora(nil)
	t.Cleanup(func() { diasporaRailEngine, diasporaRailRepo = nil, nil })
	return d
}

// doDiaspora issues one JSON request against a single handler with
// verified claims + tenant injected into the context (the middleware's
// job in production; apiRoutes wiring is the lead's integration step).
func doDiaspora(t *testing.T, h http.HandlerFunc, method, path, body string,
	claims *authn.Claims, pathVals map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx := tenancy.WithTenant(req.Context(), "t1")
	if claims != nil {
		ctx = authn.WithClaims(ctx, claims)
	}
	req = req.WithContext(ctx)
	for k, v := range pathVals {
		req.SetPathValue(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func decodeDiaspora[T any](t *testing.T, rr *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	return out
}

// diasporaActiveLink drives a deps through register -> activate -> link
// -> grant and returns (sponsor, link).
func diasporaActiveLink(t *testing.T, d *deps) (diaspora.Sponsor, diaspora.Link) {
	t.Helper()
	rr := doDiaspora(t, d.diasporaSponsorCreate, http.MethodPost, "/api/v1/diaspora/sponsors",
		`{"full_name":"Ada Lovelace","country":"GB","email":"ada@example.uk","id_doc_ref":"passport-1"}`,
		diasporaStaffClaims, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("sponsor create = %d: %s", rr.Code, rr.Body.String())
	}
	sp := decodeDiaspora[struct {
		Sponsor diaspora.Sponsor `json:"sponsor"`
	}](t, rr).Sponsor
	if sp.Status != diaspora.SponsorPending {
		t.Fatalf("sponsor status = %s", sp.Status)
	}
	rr = doDiaspora(t, d.diasporaSponsorActivate, http.MethodPost,
		"/api/v1/diaspora/sponsors/"+sp.ID+"/activate", `{}`, diasporaStaffClaims, map[string]string{"id": sp.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("activate = %d: %s", rr.Code, rr.Body.String())
	}
	rr = doDiaspora(t, d.diasporaLinkCreate, http.MethodPost, "/api/v1/diaspora/links",
		`{"sponsor_id":"`+sp.ID+`","beneficiary_rsa":"RSA-001"}`, diasporaStaffClaims, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("link create = %d: %s", rr.Code, rr.Body.String())
	}
	l := decodeDiaspora[struct {
		Link diaspora.Link `json:"link"`
	}](t, rr).Link
	rr = doDiaspora(t, d.diasporaLinkConsent, http.MethodPost,
		"/api/v1/diaspora/links/"+l.ID+"/consent", `{}`, diasporaMemberClaims, map[string]string{"id": l.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("consent = %d: %s", rr.Code, rr.Body.String())
	}
	return sp, l
}

func TestDiasporaStaffGating(t *testing.T) {
	d := diasporaTestDeps(t)
	// No claims -> 403 on every staff route.
	for name, h := range map[string]http.HandlerFunc{
		"sponsors":  d.diasporaSponsorCreate,
		"links":     d.diasporaLinkCreate,
		"quotes":    d.diasporaQuoteCreate,
		"remit":     d.diasporaRemittanceCreate,
		"schedules": d.diasporaScheduleCreate,
		"fx-status": d.diasporaFXStatus,
	} {
		if rr := doDiaspora(t, h, http.MethodPost, "/x", `{}`, nil, nil); rr.Code != http.StatusForbidden {
			t.Fatalf("%s without claims = %d, want 403", name, rr.Code)
		}
	}
	// A member token is not staff.
	if rr := doDiaspora(t, d.diasporaSponsorCreate, http.MethodPost, "/x", `{}`, diasporaMemberClaims, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("member creating sponsor = %d, want 403", rr.Code)
	}
}

func TestDiasporaConsentOwnsRSA(t *testing.T) {
	d := diasporaTestDeps(t)
	_, l := diasporaActiveLink(t, d)
	// A member who does NOT own the beneficiary RSA is 403.
	stranger := &authn.Claims{Subject: "RSA-999", Actor: "RSA-999", TenantID: "t1",
		Roles: []authn.Role{authn.RoleMember}, RSAIDs: []string{"RSA-999"}}
	rr := doDiaspora(t, d.diasporaLinkRevoke, http.MethodPost,
		"/api/v1/diaspora/links/"+l.ID+"/revoke", `{}`, stranger, map[string]string{"id": l.ID})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("stranger revoke = %d, want 403", rr.Code)
	}
	// The beneficiary can revoke.
	rr = doDiaspora(t, d.diasporaLinkRevoke, http.MethodPost,
		"/api/v1/diaspora/links/"+l.ID+"/revoke", `{}`, diasporaMemberClaims, map[string]string{"id": l.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("beneficiary revoke = %d: %s", rr.Code, rr.Body.String())
	}
	if got := decodeDiaspora[struct {
		Link diaspora.Link `json:"link"`
	}](t, rr).Link.Consent; got != diaspora.ConsentRevoked {
		t.Fatalf("consent = %s, want REVOKED", got)
	}
}

func TestDiasporaFullMoneyFlow(t *testing.T) {
	d := diasporaTestDeps(t)
	_, l := diasporaActiveLink(t, d)

	// Quote: 100 USD @ 1500.000000 -> 15,000,000 kobo.
	rr := doDiaspora(t, d.diasporaQuoteCreate, http.MethodPost, "/api/v1/diaspora/quotes",
		`{"currency":"USD","amount_cents":10000}`, diasporaStaffClaims, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("quote = %d: %s", rr.Code, rr.Body.String())
	}
	q := decodeDiaspora[struct {
		QuoteID      string     `json:"quote_id"`
		FXRateMicros int64      `json:"fx_rate_micros"`
		NGNKobo      money.Kobo `json:"ngn_kobo"`
	}](t, rr)
	if q.FXRateMicros != 1_500_000_000 || q.NGNKobo != money.Kobo(15_000_000) {
		t.Fatalf("quote = %+v", q)
	}

	// Initiate.
	rr = doDiaspora(t, d.diasporaRemittanceCreate, http.MethodPost, "/api/v1/diaspora/remittances",
		`{"link_id":"`+l.ID+`","quote_id":"`+q.QuoteID+`"}`, diasporaStaffClaims, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("remittance = %d: %s", rr.Code, rr.Body.String())
	}
	rem := decodeDiaspora[struct {
		Remittance diaspora.Remittance `json:"remittance"`
	}](t, rr).Remittance
	if rem.Status != diaspora.RemitInitiated {
		t.Fatalf("status = %s", rem.Status)
	}

	// Unsigned callback -> 401; the row stays INITIATED.
	body := `{"remittance_id":"` + rem.ID + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/diaspora/webhooks/funded", strings.NewReader(body))
	req = req.WithContext(tenancy.WithTenant(req.Context(), "t1"))
	rr = httptest.NewRecorder()
	d.diasporaFundingWebhook(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook = %d, want 401", rr.Code)
	}

	// HMAC-signed callback settles: ledger posts Dr diaspora-float / Cr
	// member-rsa:RSA-001.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/diaspora/webhooks/funded", strings.NewReader(body))
	req.Header.Set("X-Diaspora-Signature", diaspora.SignFunding([]byte("test-webhook-secret"), []byte(body)))
	req = req.WithContext(tenancy.WithTenant(req.Context(), "t1"))
	rr = httptest.NewRecorder()
	d.diasporaFundingWebhook(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("signed webhook = %d: %s", rr.Code, rr.Body.String())
	}
	settled := decodeDiaspora[struct {
		Remittance diaspora.Remittance `json:"remittance"`
	}](t, rr).Remittance
	if settled.Status != diaspora.RemitSettled || settled.SettledAt == nil {
		t.Fatalf("settled = %+v", settled)
	}
	if bal := d.ledger.Balance(diaspora.FloatAccountID); bal != money.Kobo(15_000_000) {
		t.Fatalf("float = %d", bal)
	}
	if bal := d.ledger.Balance(diaspora.RSAAccountID("RSA-001")); bal != money.Kobo(15_000_000) {
		t.Fatalf("rsa = %d", bal)
	}

	// Webhook replay is an idempotent no-op (still one journal entry).
	entriesBefore := len(d.ledger.Entries())
	req = httptest.NewRequest(http.MethodPost, "/api/v1/diaspora/webhooks/funded", strings.NewReader(body))
	req.Header.Set("X-Diaspora-Signature", diaspora.SignFunding([]byte("test-webhook-secret"), []byte(body)))
	req = req.WithContext(tenancy.WithTenant(req.Context(), "t1"))
	rr = httptest.NewRecorder()
	d.diasporaFundingWebhook(rr, req)
	if rr.Code != http.StatusOK || len(d.ledger.Entries()) != entriesBefore {
		t.Fatalf("replay = %d, entries %d -> %d", rr.Code, entriesBefore, len(d.ledger.Entries()))
	}

	// Refund (staff) posts the exact reversal.
	rr = doDiaspora(t, d.diasporaRemittanceRefund, http.MethodPost,
		"/api/v1/diaspora/remittances/"+rem.ID+"/refund", `{}`, diasporaStaffClaims, map[string]string{"id": rem.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("refund = %d: %s", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(diaspora.RSAAccountID("RSA-001")); bal != 0 {
		t.Fatalf("rsa after refund = %d, want 0", bal)
	}
	if bal := d.ledger.Balance(diaspora.FloatAccountID); bal != 0 {
		t.Fatalf("float after refund = %d, want 0", bal)
	}
	// The refund is reversal-linked in the journal.
	var sawRev bool
	for _, e := range d.ledger.Entries() {
		if e.Reference == "REV:diaspora:in:"+rem.ID {
			sawRev = true
		}
	}
	if !sawRev {
		t.Fatal("no REV: refund entry")
	}

	// List with filters.
	rr = doDiaspora(t, d.diasporaRemittanceList, http.MethodGet,
		"/api/v1/diaspora/remittances?status=REFUNDED", "", diasporaStaffClaims, nil)
	list := decodeDiaspora[struct {
		Remittances []diaspora.Remittance `json:"remittances"`
	}](t, rr)
	if len(list.Remittances) != 1 || list.Remittances[0].ID != rem.ID {
		t.Fatalf("refunded list = %+v", list)
	}
	rr = doDiaspora(t, d.diasporaRemittanceList, http.MethodGet,
		"/api/v1/diaspora/remittances?status=SETTLED", "", diasporaStaffClaims, nil)
	if n := len(decodeDiaspora[struct {
		Remittances []diaspora.Remittance `json:"remittances"`
	}](t, rr).Remittances); n != 0 {
		t.Fatalf("settled list = %d, want 0", n)
	}
}

func TestDiasporaConsentGatesRemittance(t *testing.T) {
	d := diasporaTestDeps(t)
	// Sponsor active, link PENDING (no consent granted).
	rr := doDiaspora(t, d.diasporaSponsorCreate, http.MethodPost, "/x",
		`{"full_name":"Ada","country":"GB","email":"a@b.c"}`, diasporaStaffClaims, nil)
	sp := decodeDiaspora[struct {
		Sponsor diaspora.Sponsor `json:"sponsor"`
	}](t, rr).Sponsor
	doDiaspora(t, d.diasporaSponsorActivate, http.MethodPost, "/x", `{}`, diasporaStaffClaims, map[string]string{"id": sp.ID})
	rr = doDiaspora(t, d.diasporaLinkCreate, http.MethodPost, "/x",
		`{"sponsor_id":"`+sp.ID+`","beneficiary_rsa":"RSA-001"}`, diasporaStaffClaims, nil)
	l := decodeDiaspora[struct {
		Link diaspora.Link `json:"link"`
	}](t, rr).Link
	rr = doDiaspora(t, d.diasporaQuoteCreate, http.MethodPost, "/x",
		`{"currency":"USD","amount_cents":10000}`, diasporaStaffClaims, nil)
	q := decodeDiaspora[struct {
		QuoteID string `json:"quote_id"`
	}](t, rr)
	rr = doDiaspora(t, d.diasporaRemittanceCreate, http.MethodPost, "/x",
		`{"link_id":"`+l.ID+`","quote_id":"`+q.QuoteID+`"}`, diasporaStaffClaims, nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("remittance with PENDING consent = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "CONSENT_NOT_GRANTED") {
		t.Fatalf("body = %s", rr.Body.String())
	}
}

func TestDiasporaFXFailClosedRoute(t *testing.T) {
	// No DIASPORA_FX_STATIC / DIASPORA_FX_URL: every quote is 503.
	t.Setenv("DIASPORA_FX_STATIC", "")
	t.Setenv("DIASPORA_FX_URL", "")
	t.Setenv("DIASPORA_FUNDING_WEBHOOK_SECRET", "")
	d := newTestDeps()
	d.wireDiaspora(nil)
	t.Cleanup(func() { diasporaRailEngine, diasporaRailRepo = nil, nil })

	rr := doDiaspora(t, d.diasporaQuoteCreate, http.MethodPost, "/x",
		`{"currency":"USD","amount_cents":10000}`, diasporaStaffClaims, nil)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "FX_UNAVAILABLE") {
		t.Fatalf("quote without provider = %d: %s", rr.Code, rr.Body.String())
	}
	// fx-status reports unconfigured.
	rr = doDiaspora(t, d.diasporaFXStatus, http.MethodGet, "/x", "", diasporaStaffClaims, nil)
	st := decodeDiaspora[map[string]any](t, rr)
	if st["configured"] != false {
		t.Fatalf("fx-status = %v", st)
	}
	// The webhook fails closed too (no secret configured).
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"remittance_id":"dr-1"}`))
	req = req.WithContext(tenancy.WithTenant(req.Context(), "t1"))
	rr = httptest.NewRecorder()
	d.diasporaFundingWebhook(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("webhook without secret = %d, want 503", rr.Code)
	}
}

func TestDiasporaSchedulesRoute(t *testing.T) {
	d := diasporaTestDeps(t)
	_, l := diasporaActiveLink(t, d)
	rr := doDiaspora(t, d.diasporaScheduleCreate, http.MethodPost, "/x",
		`{"link_id":"`+l.ID+`","currency":"USD","amount_cents":5000,"cadence":"MONTHLY","next_run":"2026-03-01"}`,
		diasporaStaffClaims, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("schedule = %d: %s", rr.Code, rr.Body.String())
	}
	// Run for 2026-03-01: one INITIATED row.
	rr = doDiaspora(t, d.diasporaSchedulesRun, http.MethodPost, "/x?date=2026-03-01", `{}`, diasporaStaffClaims, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("run = %d: %s", rr.Code, rr.Body.String())
	}
	run := decodeDiaspora[struct {
		Created []diaspora.Remittance `json:"created"`
	}](t, rr)
	if len(run.Created) != 1 || run.Created[0].Status != diaspora.RemitInitiated {
		t.Fatalf("run = %+v", run)
	}
	// Idempotent re-run.
	rr = doDiaspora(t, d.diasporaSchedulesRun, http.MethodPost, "/x?date=2026-03-01", `{}`, diasporaStaffClaims, nil)
	if n := len(decodeDiaspora[struct {
		Created []diaspora.Remittance `json:"created"`
	}](t, rr).Created); n != 0 {
		t.Fatalf("re-run created %d", n)
	}
	// List.
	rr = doDiaspora(t, d.diasporaScheduleList, http.MethodGet, "/x", "", diasporaStaffClaims, nil)
	if n := len(decodeDiaspora[struct {
		Schedules []diaspora.Schedule `json:"schedules"`
	}](t, rr).Schedules); n != 1 {
		t.Fatalf("schedules = %d", n)
	}
}

func TestDiasporaUnconfigured(t *testing.T) {
	d := newTestDeps()
	diasporaRailEngine = nil // simulate unwired boot
	rr := doDiaspora(t, d.diasporaSponsorList, http.MethodGet, "/x", "", diasporaStaffClaims, nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired = %d, want 503", rr.Code)
	}
}

func TestDiasporaFXStatusStatic(t *testing.T) {
	d := diasporaTestDeps(t)
	rr := doDiaspora(t, d.diasporaFXStatus, http.MethodGet, "/x", "", diasporaStaffClaims, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("fx-status = %d", rr.Code)
	}
	st := decodeDiaspora[map[string]any](t, rr)
	if st["configured"] != true || st["non_production"] != true {
		t.Fatalf("fx-status = %v", st)
	}
	rates, ok := st["rates"].(map[string]any)
	if !ok || rates["USD"] != float64(1_500_000_000) {
		t.Fatalf("rates = %v", st["rates"])
	}
}

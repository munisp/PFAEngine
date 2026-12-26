package main

// Wave 13 Track G tests: PRA s.11 penalty settlement — the settle route,
// the WORM ledger entries it posts (Dr custody-cash / Cr penalty-
// receivable, refs penalty-settle:{tenant}|{employer}|{period}|m{n}),
// double-settle 409, amount-mismatch 400, fail-closed 503 without the
// durable ledger, and the arrears-source netting the PCC pack consumes.
// Live-DB coverage is gated on TEST_DATABASE_URL; the unique per-run
// tenant isolates the ledger from any other state.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/store"
)

// settleTestServer wires the settle route against the live test DB with a
// unique tenant and returns the handler + repo + tenant.
func settleTestServer(t *testing.T) (http.Handler, *store.LedgerRepo, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	t.Setenv("DATABASE_URL", dsn)
	mu.Lock()
	employers = map[string]*Employer{}
	caseByEmployer = map[string]string{}
	mu.Unlock()
	settleDB, settleRepo = nil, nil
	mux := http.NewServeMux()
	registerPenaltySettle(mux)
	if settleRepo == nil {
		t.Fatal("settle repo not wired with DATABASE_URL set")
	}
	tenant := "settle-" + time.Now().Format("20060102150405.000000000")
	return appx.TenantMiddleware(mux), settleRepo, tenant
}

func settleReq(t *testing.T, h http.Handler, tenant, actor, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/employers/emp-1/penalties/settle", strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", tenant)
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// postCharge writes one accrued penalty charge entry the way member-svc's
// ensurePenaltyCharges does (Dr penalty-receivable / Cr penalty income).
func postCharge(t *testing.T, repo *store.LedgerRepo, tenant, employer, period string, month int, amount money.Kobo) {
	t.Helper()
	entry := ledger.Entry{
		ID:        penalty.SettleEntryID(tenant, employer, period, month) + "-charge",
		TenantID:  tenant,
		Memo:      "PRA s.11 late-remittance penalty (test charge)",
		Reference: penalty.ChargeRef(tenant, employer, period, month),
		PostedAt:  time.Now().UTC(),
		Postings: []ledger.Posting{
			{AccountID: penalty.ReceivableAccountID(tenant, employer), Debit: amount},
			{AccountID: penalty.IncomeAccountID(tenant), Credit: amount},
		},
	}
	if err := repo.SaveEntry(context.Background(), tenant, entry); err != nil {
		t.Fatal(err)
	}
}

func TestPenaltySettleMonth(t *testing.T) {
	h, repo, tenant := settleTestServer(t)
	seedEmployer("emp-1", tenant)
	ctx := context.Background()

	postCharge(t, repo, tenant, "emp-1", "2026-01", 1, money.NGN(2000))
	postCharge(t, repo, tenant, "emp-1", "2026-01", 2, money.NGN(2000))

	// Staff gating.
	if rec := settleReq(t, h, tenant, "", `{"period":"2026-01","month":1,"amount_kobo":200000,"bank_ref":"RRR-1"}`); rec.Code != 403 {
		t.Fatalf("no actor = %d, want 403", rec.Code)
	}
	// Amount must equal the outstanding (full settlement only).
	if rec := settleReq(t, h, tenant, "ops-1", `{"period":"2026-01","month":1,"amount_kobo":100,"bank_ref":"RRR-1"}`); rec.Code != 400 {
		t.Fatalf("mismatch = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	// Settle month 1 in full.
	rec := settleReq(t, h, tenant, "ops-1", `{"period":"2026-01","month":1,"amount_kobo":200000,"bank_ref":"RRR-1"}`)
	if rec.Code != 201 {
		t.Fatalf("settle = %d (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	settlement, _ := body["settlement"].(map[string]any)
	entries, _ := settlement["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("settled entries = %v", settlement)
	}

	// The WORM entry is on the journal: Dr custody-cash / Cr AR,
	// reference penalty-settle:{tenant}|emp-1|2026-01|m1.
	bal, err := repo.ComputeBalance(ctx, tenant, penalty.ReceivableAccountID(tenant, "emp-1"))
	if err != nil {
		t.Fatal(err)
	}
	if bal != int64(money.NGN(2000)) {
		t.Fatalf("AR balance = %d, want 200000 (one charge netted)", bal)
	}

	// Double-settle of the same charge -> 409 ALREADY_SETTLED.
	rec = settleReq(t, h, tenant, "ops-1", `{"period":"2026-01","month":1,"amount_kobo":200000,"bank_ref":"RRR-2"}`)
	if rec.Code != 409 {
		t.Fatalf("double-settle = %d (%s), want 409", rec.Code, rec.Body.String())
	}

	// Netting: the PCC arrears source now reports only month 2.
	charges, err := outstandingPenaltyCharges(ctx, settleDB, tenant, "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(charges) != 1 || charges[0].Month != 2 || charges[0].Outstanding != money.NGN(2000) {
		t.Fatalf("netted charges = %+v", charges)
	}
	src := ledgerArrearsSource{db: settleDB}
	positions, err := src.OutstandingArrears(ctx, tenant, "emp-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(positions) != 1 || positions[0].Outstanding != money.NGN(2000) {
		t.Fatalf("arrears positions = %+v", positions)
	}
}

func TestPenaltySettleWholePeriod(t *testing.T) {
	h, repo, tenant := settleTestServer(t)
	seedEmployer("emp-1", tenant)
	ctx := context.Background()

	postCharge(t, repo, tenant, "emp-1", "2026-02", 1, money.NGN(1500))
	postCharge(t, repo, tenant, "emp-1", "2026-02", 2, money.NGN(1500))
	postCharge(t, repo, tenant, "emp-1", "2026-03", 1, money.NGN(900)) // other period untouched

	// Settle the whole 2026-02 period (no month).
	rec := settleReq(t, h, tenant, "ops-1", `{"period":"2026-02","amount_kobo":300000,"bank_ref":"RRR-9"}`)
	if rec.Code != 201 {
		t.Fatalf("settle period = %d (%s)", rec.Code, rec.Body.String())
	}
	charges, err := outstandingPenaltyCharges(ctx, settleDB, tenant, "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(charges) != 1 || charges[0].Period != "2026-03" {
		t.Fatalf("remaining charges = %+v", charges)
	}

	// Whole-period double-settle -> 409 ALREADY_SETTLED.
	rec = settleReq(t, h, tenant, "ops-1", `{"period":"2026-02","amount_kobo":300000,"bank_ref":"RRR-10"}`)
	if rec.Code != 409 {
		t.Fatalf("period double-settle = %d, want 409", rec.Code)
	}

	// A period never accrued -> 404 NO_OUTSTANDING_CHARGE.
	rec = settleReq(t, h, tenant, "ops-1", `{"period":"2026-05","amount_kobo":100,"bank_ref":"RRR-11"}`)
	if rec.Code != 404 {
		t.Fatalf("never-accrued = %d, want 404", rec.Code)
	}

	// Validation: bad period, missing bank_ref.
	if rec := settleReq(t, h, tenant, "ops-1", `{"period":"2026/02","amount_kobo":1,"bank_ref":"x"}`); rec.Code != 400 {
		t.Fatalf("bad period = %d, want 400", rec.Code)
	}
	if rec := settleReq(t, h, tenant, "ops-1", `{"period":"2026-02","amount_kobo":1}`); rec.Code != 400 {
		t.Fatalf("missing bank_ref = %d, want 400", rec.Code)
	}
}

func TestPenaltySettleFailClosedWithoutLedger(t *testing.T) {
	// No DATABASE_URL: the settle route must fail closed (503) — money
	// never moves without the WORM journal.
	t.Setenv("DATABASE_URL", "")
	mu.Lock()
	employers = map[string]*Employer{}
	caseByEmployer = map[string]string{}
	mu.Unlock()
	settleDB, settleRepo = nil, nil
	mux := http.NewServeMux()
	registerPenaltySettle(mux)
	if settleRepo != nil {
		t.Fatal("repo wired without DATABASE_URL")
	}
	seedEmployer("emp-1", "acme")
	rec := settleReq(t, appx.TenantMiddleware(mux), "acme", "ops-1",
		`{"period":"2026-01","month":1,"amount_kobo":100,"bank_ref":"RRR-1"}`)
	if rec.Code != 503 {
		t.Fatalf("no ledger = %d, want 503", rec.Code)
	}
}

func TestPenaltyRefVocabulary(t *testing.T) {
	// The charge ref mirrors member-svc's accrual format byte-for-byte;
	// the settle ref maps 1:1 (the netting join key).
	c := penalty.ChargeRef("acme", "emp-1", "2026-01", 3)
	if c != "penalty:acme|emp-1|2026-01|m3" {
		t.Fatalf("charge ref %q", c)
	}
	s, ok := penalty.SettleRefForCharge(c)
	if !ok || s != "penalty-settle:acme|emp-1|2026-01|m3" {
		t.Fatalf("settle ref %q %v", s, ok)
	}
	if back, ok := penalty.ChargeRefForSettle(s); !ok || back != c {
		t.Fatalf("round trip %q %v", back, ok)
	}
	if _, ok := penalty.SettleRefForCharge("recon:x"); ok {
		t.Fatal("non-penalty ref must not map")
	}
	e := penalty.SettlementEntry("acme", "emp-1", "2026-01", 3, money.NGN(100), "RRR-1", time.Now())
	var deb, cred money.Kobo
	for _, p := range e.Postings {
		deb += p.Debit
		cred += p.Credit
	}
	if deb != cred || deb != money.NGN(100) {
		t.Fatalf("unbalanced settlement entry %+v", e)
	}
	if e.Postings[0].AccountID != penalty.CashAccountID ||
		e.Postings[1].AccountID != penalty.ReceivableAccountID("acme", "emp-1") {
		t.Fatalf("postings %+v", e.Postings)
	}
}

// --- Wave 19 Track A: GET /v1/employers/{id}/penalties/settlements --------

func settlementsReq(t *testing.T, h http.Handler, tenant, employer, actor string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/v1/employers/"+employer+"/penalties/settlements", nil)
	req.Header.Set("X-Tenant-ID", tenant)
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func settlementsList(t *testing.T, rec *httptest.ResponseRecorder) []any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	list, _ := body["settlements"].([]any)
	return list
}

// TestPenaltySettlementsEmpty: no settlements recorded -> 200 with an
// empty list (never an error).
func TestPenaltySettlementsEmpty(t *testing.T) {
	h, _, tenant := settleTestServer(t)
	seedEmployer("emp-1", tenant)
	rec := settlementsReq(t, h, tenant, "emp-1", "ops-1")
	if rec.Code != 200 {
		t.Fatalf("empty list = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := settlementsList(t, rec); len(got) != 0 {
		t.Fatalf("settlements = %v, want empty", got)
	}
}

// TestPenaltySettlementsAfterSettle: a settled charge shows up on the
// read side with its reference and integer-kobo amount.
func TestPenaltySettlementsAfterSettle(t *testing.T) {
	h, repo, tenant := settleTestServer(t)
	seedEmployer("emp-1", tenant)

	postCharge(t, repo, tenant, "emp-1", "2026-01", 1, money.NGN(2000))
	postCharge(t, repo, tenant, "emp-1", "2026-01", 2, money.NGN(2000))

	if rec := settlementsReq(t, h, tenant, "emp-1", "ops-1"); rec.Code != 200 || len(settlementsList(t, rec)) != 0 {
		t.Fatalf("pre-settle list = %d %v", rec.Code, settlementsList(t, rec))
	}
	rec := settleReq(t, h, tenant, "ops-1", `{"period":"2026-01","month":1,"amount_kobo":200000,"bank_ref":"RRR-1"}`)
	if rec.Code != 201 {
		t.Fatalf("settle = %d (%s)", rec.Code, rec.Body.String())
	}
	rec = settlementsReq(t, h, tenant, "emp-1", "ops-1")
	if rec.Code != 200 {
		t.Fatalf("list = %d (%s)", rec.Code, rec.Body.String())
	}
	got := settlementsList(t, rec)
	if len(got) != 1 {
		t.Fatalf("settlements = %v, want exactly the m1 entry", got)
	}
	s, _ := got[0].(map[string]any)
	if s["reference"] != "penalty-settle:"+tenant+"|emp-1|2026-01|m1" {
		t.Fatalf("reference = %v", s["reference"])
	}
	if s["amount_kobo"] != float64(200000) || s["month"] != float64(1) || s["period"] != "2026-01" {
		t.Fatalf("settlement row = %v", s)
	}
}

// TestPenaltySettlementsTenantIsolation: settlements recorded under one
// tenant never surface under another tenant, same employer id.
func TestPenaltySettlementsTenantIsolation(t *testing.T) {
	h, repo, tenantA := settleTestServer(t)
	tenantB := tenantA + "-other"
	seedEmployer("emp-1", tenantA)
	seedEmployer("emp-1", tenantB)

	postCharge(t, repo, tenantA, "emp-1", "2026-01", 1, money.NGN(1500))
	rec := settleReq(t, h, tenantA, "ops-1", `{"period":"2026-01","month":1,"amount_kobo":150000,"bank_ref":"RRR-1"}`)
	if rec.Code != 201 {
		t.Fatalf("settle = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := settlementsList(t, settlementsReq(t, h, tenantA, "emp-1", "ops-1")); len(got) != 1 {
		t.Fatalf("tenant A settlements = %v, want 1", got)
	}
	rec = settlementsReq(t, h, tenantB, "emp-1", "ops-1")
	if rec.Code != 200 {
		t.Fatalf("tenant B list = %d", rec.Code)
	}
	if got := settlementsList(t, rec); len(got) != 0 {
		t.Fatalf("tenant B settlements = %v, want empty (tenant isolation)", got)
	}
}

// TestPenaltySettlementsGates: staff gate (403), unknown employer (404),
// fail-closed 503 without the durable ledger — all hermetic (no DB).
func TestPenaltySettlementsGates(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	mu.Lock()
	employers = map[string]*Employer{}
	caseByEmployer = map[string]string{}
	mu.Unlock()
	settleDB, settleRepo = nil, nil
	mux := http.NewServeMux()
	registerPenaltySettle(mux)
	h := appx.TenantMiddleware(mux)
	seedEmployer("emp-1", "acme")

	if rec := settlementsReq(t, h, "acme", "emp-1", ""); rec.Code != 403 {
		t.Fatalf("no actor = %d, want 403", rec.Code)
	}
	if rec := settlementsReq(t, h, "acme", "emp-unknown", "ops-1"); rec.Code != 404 {
		t.Fatalf("unknown employer = %d, want 404", rec.Code)
	}
	if rec := settlementsReq(t, h, "acme", "emp-1", "ops-1"); rec.Code != 503 {
		t.Fatalf("no ledger = %d, want 503", rec.Code)
	}
}

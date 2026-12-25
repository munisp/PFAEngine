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

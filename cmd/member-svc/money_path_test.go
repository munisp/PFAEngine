package main

// Wave-2 money-path tests: contribution -> unit allocation (idempotent),
// recon resolution -> real ledger postings, PRA s.11 penalty wiring +
// PenCom default report, and statement completeness.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/funds"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/recon"
	"github.com/munisp/pfaengine/internal/statement"
)

// uploadCSV posts one contribution schedule upload and decodes the
// response envelope.
func uploadCSV(t *testing.T, h http.Handler, query, csv string) (int, map[string]any) {
	t.Helper()
	rr := do(t, h, http.MethodPost, "/api/v1/contributions/upload?"+query, "t1", csv)
	var out map[string]any
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatalf("upload decode: %v (%s)", err, rr.Body.String())
	}
	return rr.Code, out
}

func TestContributionAllocatesUnitsEndToEnd(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	id := onboardMember(t, h) // dob 1990-01-01 -> Fund II default (age <= 49)

	// Publish today's Fund II NAV: 25,000 kobo (NGN 250) per unit.
	if err := d.funds.PublishNAV(funds.FundII, funds.Today(), money.Kobo(25000)); err != nil {
		t.Fatal(err)
	}
	// 8% + 10% of 80,000,000 kobo gross = 14,400,000 kobo remitted.
	csv := "rsa_pin,gross_kobo,voluntary_kobo,is_ppp,received_kobo\n" + id + ",80000000,0,false,14400000\n"
	code, up := uploadCSV(t, h, "employer=emp-1&period=2026-11", csv)
	if code != 201 {
		t.Fatalf("upload status = %d (%v)", code, up)
	}
	if up["posted_lines"].(float64) != 1 || up["duplicates"].(float64) != 0 {
		t.Fatalf("upload response = %v", up)
	}
	// Units minted at NAV: 14,400,000 kobo / 25,000 kobo/unit = 576 units.
	hs := d.funds.Holdings(id)
	if len(hs) != 1 || hs[0].FundID != funds.FundII {
		t.Fatalf("holdings = %+v", hs)
	}
	wantUnits, err := money.AllocateUnits(money.Kobo(14400000), money.Kobo(25000))
	if err != nil {
		t.Fatal(err)
	}
	if hs[0].Units != wantUnits {
		t.Fatalf("units = %s, want %s", hs[0].Units, wantUnits)
	}
	if got := up["units_allocated"]; got != wantUnits.String() {
		t.Fatalf("units_allocated = %v, want %s", got, wantUnits)
	}
	if nm, _ := up["nav_missing"].([]any); len(nm) != 0 {
		t.Fatalf("nav_missing = %v", nm)
	}

	// Idempotency: re-uploading the same line must not double-post cash
	// or double-mint units.
	code, up2 := uploadCSV(t, h, "employer=emp-1&period=2026-11", csv)
	if code != 201 {
		t.Fatalf("re-upload status = %d (%v)", code, up2)
	}
	if up2["duplicates"].(float64) != 1 || up2["posted_lines"].(float64) != 0 {
		t.Fatalf("re-upload response = %v", up2)
	}
	if bal := d.ledger.Balance(rsaAccount(id)); bal != money.Kobo(14400000) {
		t.Fatalf("balance after re-upload = %s", bal.Naira())
	}
	if hs := d.funds.Holdings(id); len(hs) != 1 || hs[0].Units != wantUnits {
		t.Fatalf("units after re-upload = %+v", hs)
	}
}

func TestContributionMissingNAVFailClosed(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	id := onboardMember(t, h)
	// No NAV published for Fund II: cash posts, but NO units are minted
	// and the line is flagged for ops review.
	csv := "rsa_pin,gross_kobo\n" + id + ",80000000\n"
	code, up := uploadCSV(t, h, "employer=emp-1&period=2026-11", csv)
	if code != 201 {
		t.Fatalf("upload status = %d (%v)", code, up)
	}
	if bal := d.ledger.Balance(rsaAccount(id)); bal != money.Kobo(14400000) {
		t.Fatalf("cash must still post; balance = %s", bal.Naira())
	}
	if hs := d.funds.Holdings(id); len(hs) != 0 {
		t.Fatalf("no units may be minted without a NAV; holdings = %+v", hs)
	}
	nm, _ := up["nav_missing"].([]any)
	if len(nm) != 1 || nm[0] != id {
		t.Fatalf("nav_missing = %v", up["nav_missing"])
	}
	// Ops review case opened (fail-closed, not a silent skip).
	cases := d.cases.List("t1", casemgmt.Filter{})
	if len(cases) != 1 || cases[0].Type != casemgmt.TypeReconBreak {
		t.Fatalf("expected an OPERATIONS recon-break case for the missing NAV, got %+v", cases)
	}
}

func TestResolvePostsLedgerMovements(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	id := onboardMember(t, h)

	// Short remittance -> AMOUNT_MISMATCH exception; the received cash
	// funds the real suspense account at upload time.
	csv := "rsa_pin,gross_kobo,voluntary_kobo,is_ppp,received_kobo\n" + id + ",80000000,0,false,14000000\n"
	if code, up := uploadCSV(t, h, "employer=emp-1&period=2026-11", csv); code != 201 {
		t.Fatalf("upload status = %d (%v)", code, up)
	}
	suspenseID := recon.SuspenseAccountID("t1")
	if bal := d.ledger.Balance(suspenseID); bal != money.Kobo(-14000000) {
		t.Fatalf("suspense should hold the received cash (credit balance), got %s", bal.Naira())
	}
	if bal := d.ledger.Balance(rsaAccount(id)); bal != 0 {
		t.Fatalf("member must not be credited before resolution, got %s", bal.Naira())
	}
	excs := d.recon.Exceptions("t1")
	if len(excs) != 1 {
		t.Fatalf("exceptions = %+v", excs)
	}
	exID := excs[0].ID

	req := httptest.NewRequest(http.MethodPost, "/api/v1/recon/exceptions/"+exID+"/resolve", strings.NewReader(`{"resolution":"RECLASSIFY"}`))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor", "ops-ada")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("resolve status = %d (%s)", rr.Code, rr.Body.String())
	}
	var resp struct {
		LedgerEntries []string `json:"ledger_entries"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.LedgerEntries) != 1 {
		t.Fatalf("ledger_entries = %v", resp.LedgerEntries)
	}
	// Member RSA credited the received amount; suspense drained to zero.
	if bal := d.ledger.Balance(rsaAccount(id)); bal != money.Kobo(14000000) {
		t.Fatalf("member balance = %s", bal.Naira())
	}
	if bal := d.ledger.Balance(suspenseID); bal != 0 {
		t.Fatalf("suspense after resolve = %s", bal.Naira())
	}
	// Metadata records the posted entry IDs for audit.
	ex, ok := d.recon.Exception(exID)
	if !ok || len(ex.LedgerEntries) != 1 || ex.LedgerEntries[0] != resp.LedgerEntries[0] {
		t.Fatalf("exception metadata = %+v", ex)
	}
}

func TestResolveRefundReturnsToCustodian(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	id := onboardMember(t, h)
	csv := "rsa_pin,gross_kobo,voluntary_kobo,is_ppp,received_kobo\n" + id + ",80000000,0,false,14000000\n"
	if code, up := uploadCSV(t, h, "employer=emp-1&period=2026-11", csv); code != 201 {
		t.Fatalf("upload status = %d (%v)", code, up)
	}
	exID := d.recon.Exceptions("t1")[0].ID
	rr := do(t, h, http.MethodPost, "/api/v1/recon/exceptions/"+exID+"/resolve", "t1", `{"resolution":"REFUND"}`)
	if rr.Code != 200 {
		t.Fatalf("refund status = %d (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(rsaAccount(id)); bal != 0 {
		t.Fatalf("refunded money must not credit the member, got %s", bal.Naira())
	}
	if bal := d.ledger.Balance(recon.SuspenseAccountID("t1")); bal != 0 {
		t.Fatalf("suspense after refund = %s", bal.Naira())
	}
	if bal := d.ledger.Balance("custody-cash"); bal != 0 {
		t.Fatalf("custody cash after refund = %s", bal.Naira())
	}
}

func TestPenaltyReport(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	id := onboardMember(t, h)

	// Employer deducted but short-remitted for an old period: 14,400,000
	// scheduled, 10,000,000 remitted -> 4,400,000 kobo principal.
	csv := "rsa_pin,gross_kobo,voluntary_kobo,is_ppp,received_kobo\n" + id + ",80000000,0,false,10000000\n"
	if code, up := uploadCSV(t, h, "employer=emp-late&period=2025-01", csv); code != 201 {
		t.Fatalf("upload status = %d (%v)", code, up)
	}

	// Staff gate: no staff role -> 403.
	rr := do(t, h, http.MethodGet, "/api/v1/pencom/penalties/report?period=2025-01", "t1", "")
	if rr.Code != 403 {
		t.Fatalf("unauthenticated staff gate status = %d, want 403", rr.Code)
	}

	getReport := func() (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pencom/penalties/report?period=2025-01", nil)
		req.Header.Set(httpsrv.TenantHeader, "t1")
		req.Header.Set("X-Actor", "ops-ada")
		req.Header.Set("X-Actor-Role", "STAFF")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatalf("report decode: %v", err)
		}
		return rec.Code, out
	}
	code, rep := getReport()
	if code != 200 {
		t.Fatalf("report status = %d (%v)", code, rep)
	}
	rows, _ := rep["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rep)
	}
	row := rows[0].(map[string]any)
	if row["employer_id"] != "emp-late" || row["status"] != "REPORTABLE" {
		t.Fatalf("row = %v", row)
	}
	// Kobo-exact penalty recomputed through the engine semantics.
	salaryPaid, err := monthEnd("2025-01")
	if err != nil {
		t.Fatal(err)
	}
	arr := penalty.Arrears{EmployerID: "emp-late", Principal: money.Kobo(4400000), SalaryPaid: salaryPaid, AsOf: time.Now().UTC()}
	wantPenalty := arr.Penalty(penalty.DefaultPenaltyBpsPerMonth)
	if got := money.Kobo(int64(row["penalty_kobo"].(float64))); got != wantPenalty {
		t.Fatalf("penalty = %s, want %s", got.Naira(), wantPenalty.Naira())
	}
	if got := money.Kobo(int64(row["amount_due_kobo"].(float64))); got != money.Kobo(4400000) {
		t.Fatalf("amount due = %s", got.Naira())
	}
	if arr.MonthsOverdue() == 0 {
		t.Fatal("test precondition: the 2025-01 remittance must be overdue")
	}
	// Penalty charge posted to the employer receivable / penalty income.
	arID := penaltyReceivableID("t1", "emp-late")
	if bal := d.ledger.Balance(arID); bal != wantPenalty {
		t.Fatalf("employer penalty receivable = %s, want %s", bal.Naira(), wantPenalty.Naira())
	}
	if bal := d.ledger.Balance(penaltyIncomeID("t1")); bal != wantPenalty {
		t.Fatalf("penalty income = %s, want %s", bal.Naira(), wantPenalty.Naira())
	}
	// Idempotent: a second report run must not double-post the charge.
	if code, rep2 := getReport(); code != 200 {
		t.Fatalf("second report status = %d (%v)", code, rep2)
	}
	if bal := d.ledger.Balance(arID); bal != wantPenalty {
		t.Fatalf("receivable after second run = %s, want %s", bal.Naira(), wantPenalty.Naira())
	}
	// Bad period shape -> 400.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pencom/penalties/report?period=nope", nil)
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor-Role", "STAFF")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("bad period status = %d, want 400", rec.Code)
	}
}

func TestStatementCompleteness(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	id := onboardMember(t, h)
	if err := d.funds.PublishNAV(funds.FundII, funds.Today(), money.Kobo(25000)); err != nil {
		t.Fatal(err)
	}
	period := time.Now().UTC().Format("2006-01")
	csv := "rsa_pin,gross_kobo\n" + id + ",80000000\n"
	if code, up := uploadCSV(t, h, "employer=emp-1&period="+period, csv); code != 201 {
		t.Fatalf("upload status = %d (%v)", code, up)
	}

	rr := do(t, h, http.MethodGet, "/api/v1/members/"+id+"/statement?period="+period, "t1", "")
	if rr.Code != 200 {
		t.Fatalf("statement status = %d (%s)", rr.Code, rr.Body.String())
	}
	var p statement.Payload
	if err := json.NewDecoder(rr.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if p.OpeningBalance != 0 || p.ClosingBalance != money.Kobo(14400000) {
		t.Fatalf("opening/closing = %s/%s", p.OpeningBalance.Naira(), p.ClosingBalance.Naira())
	}
	// Transactions: the contribution posting with a running balance.
	if len(p.Transactions) != 1 {
		t.Fatalf("transactions = %+v", p.Transactions)
	}
	tx := p.Transactions[0]
	if tx.Amount != money.Kobo(14400000) || tx.Balance != money.Kobo(14400000) {
		t.Fatalf("txn = %+v", tx)
	}
	if !strings.Contains(tx.Description, "contribution") {
		t.Fatalf("txn memo = %q", tx.Description)
	}
	// Holdings: Fund II units valued at the published NAV.
	if len(p.Holdings) != 1 || p.Holdings[0].FundID != funds.FundII {
		t.Fatalf("holdings = %+v", p.Holdings)
	}
	h0 := p.Holdings[0]
	wantUnits, _ := money.AllocateUnits(money.Kobo(14400000), money.Kobo(25000))
	if h0.Units != wantUnits || h0.NAVKobo != money.Kobo(25000) {
		t.Fatalf("holding = %+v", h0)
	}
	if h0.ValueKobo != money.ValueUnits(wantUnits, money.Kobo(25000)) {
		t.Fatalf("holding value = %s", h0.ValueKobo.Naira())
	}

	// A statement for the NEXT month carries the closing balance forward
	// as its opening balance with no transactions.
	next := time.Now().UTC().AddDate(0, 1, 0).Format("2006-01")
	rr = do(t, h, http.MethodGet, "/api/v1/members/"+id+"/statement?period="+next, "t1", "")
	if rr.Code != 200 {
		t.Fatalf("next statement status = %d", rr.Code)
	}
	var p2 statement.Payload
	if err := json.NewDecoder(rr.Body).Decode(&p2); err != nil {
		t.Fatal(err)
	}
	if p2.OpeningBalance != money.Kobo(14400000) || len(p2.Transactions) != 0 {
		t.Fatalf("next opening/txns = %s/%+v", p2.OpeningBalance.Naira(), p2.Transactions)
	}
}

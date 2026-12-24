package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/munisp/pfaengine/internal/fcy"
)

func newFCYDeps() *deps {
	d := newTestDeps()
	d.fcy = fcy.NewEngine()
	return d
}

// onboardFCYMember onboards one KYC-verified member and returns its ID.
func onboardFCYMember(t *testing.T, h http.Handler) string {
	t.Helper()
	rr := do(t, h, http.MethodPost, "/api/v1/members", "t1",
		`{"full_name":"Dia Spora","dob":"1990-06-01","nin":"12345678901","phone":"+2348000000099"}`)
	if rr.Code != 201 {
		t.Fatalf("onboard status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		MemberID string `json:"member_id"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.MemberID
}

func TestFCYAccountLifecycle(t *testing.T) {
	d := newFCYDeps()
	h := d.handler()
	memberID := onboardFCYMember(t, h)
	base := "/api/v1/members/" + memberID + "/fcy"

	// Mutations are staff-gated: no role header is 403.
	rr := do(t, h, http.MethodPost, base+"/account", "t1", `{}`)
	if rr.Code != 403 {
		t.Fatalf("unstaffed open status = %d, want 403", rr.Code)
	}

	// Staff open (201), idempotent re-open (200).
	rr = doHdr(t, h, http.MethodPost, base+"/account", "t1", `{}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("open status = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, base+"/account", "t1", `{}`, staffHdr)
	if rr.Code != 200 {
		t.Fatalf("re-open status = %d, want 200", rr.Code)
	}

	// Contribute $20,000 (> $10,000 threshold → NFIU reportable), 60/40
	// contingent/retirement (PenCom Sep-2025).
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":2000000,"tx_id":"tx-1"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("contribute status = %d (%s)", rr.Code, rr.Body.String())
	}
	var contrib struct {
		Account struct {
			RetirementCents int64 `json:"retirement_cents"`
			ContingentCents int64 `json:"contingent_cents"`
		} `json:"account"`
		NFIUReportable bool `json:"nfiu_reportable"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&contrib); err != nil {
		t.Fatal(err)
	}
	if !contrib.NFIUReportable {
		t.Fatal("$20,000 contribution must be NFIU reportable")
	}
	if contrib.Account.ContingentCents != 1200000 || contrib.Account.RetirementCents != 800000 {
		t.Fatalf("split = %+v", contrib.Account)
	}

	// Replay of the same tx_id is a read-back no-op (no double posting).
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":2000000,"tx_id":"tx-1"}`, staffHdr)
	if rr.Code != 200 {
		t.Fatalf("duplicate tx_id status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	var dup struct {
		Duplicate bool `json:"duplicate"`
	}
	_ = json.NewDecoder(rr.Body).Decode(&dup)
	if !dup.Duplicate {
		t.Fatal("duplicate flag missing on replayed tx_id")
	}
	if bal := d.ledger.Balance(fcyMemberID(memberID)); int64(bal) != 2000000 {
		t.Fatalf("ledger double-posted: balance = %d", bal)
	}

	// First withdrawal inside the 6-month seasoning window is rejected
	// (engine rule; nothing reaches the ledger).
	rr = doHdr(t, h, http.MethodPost, base+"/withdrawals", "t1",
		`{"amount_cents":1000,"tx_id":"tx-w1"}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("seasoning withdrawal status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(fcyMemberID(memberID)); int64(bal) != 2000000 {
		t.Fatalf("rejected withdrawal moved money: balance = %d", bal)
	}

	// Member self-service read (dev-bridge subject == member ID) and staff
	// read both pass; a different member is 403.
	rr = do(t, h, http.MethodGet, base+"/balance", "t1", "")
	if rr.Code != 403 {
		t.Fatalf("anonymous-member balance status = %d, want 403", rr.Code)
	}
	rr = doHdr(t, h, http.MethodGet, base+"/balance", "t1", "",
		map[string]string{"X-Actor": memberID})
	if rr.Code != 200 {
		t.Fatalf("self-service balance status = %d (%s)", rr.Code, rr.Body.String())
	}
	var balOut struct {
		LedgerBalanceCents int64 `json:"ledger_balance_cents"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&balOut); err != nil {
		t.Fatal(err)
	}
	if balOut.LedgerBalanceCents != 2000000 {
		t.Fatalf("ledger projection = %d", balOut.LedgerBalanceCents)
	}
	rr = doHdr(t, h, http.MethodGet, base+"/statement?period=2026-11", "t1", "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("statement status = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestFCYContributeRequiresAccount(t *testing.T) {
	d := newFCYDeps()
	h := d.handler()
	memberID := onboardFCYMember(t, h)
	rr := doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/fcy/contributions", "t1",
		`{"amount_cents":100}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("contribute without account status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
}

func TestFCYReturnSurface(t *testing.T) {
	d := newFCYDeps()
	h := d.handler()

	// Staff-gated.
	rr := do(t, h, http.MethodPost, "/api/v1/fcy/returns", "t1",
		`{"ref":"fcy-r1","amount_cents":250000}`)
	if rr.Code != 403 {
		t.Fatalf("unstaffed return status = %d, want 403", rr.Code)
	}

	// Initiate (201): the ledger legs post custody-credit / suspense-debit.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/fcy/returns", "t1",
		`{"ref":"fcy-r1","amount_cents":250000}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("initiate status = %d (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(fcyUnappliedID("t1")); int64(bal) != -250000 {
		t.Fatalf("unapplied suspense = %d, want -250000 (returned ahead of receipt booking)", bal)
	}
	if bal := d.ledger.Balance(fcyCustodyID("t1")); int64(bal) != -250000 {
		t.Fatalf("custody = %d, want -250000 (cash out)", bal)
	}

	// Duplicate ref is a 409 (the worker activity reconciles by read-back).
	rr = doHdr(t, h, http.MethodPost, "/api/v1/fcy/returns", "t1",
		`{"ref":"fcy-r1","amount_cents":250000}`, staffHdr)
	if rr.Code != 409 {
		t.Fatalf("duplicate return status = %d, want 409", rr.Code)
	}

	// Read-back probe.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/fcy/returns/fcy-r1", "t1", "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("read-back status = %d", rr.Code)
	}
	var ret struct {
		Ref   string `json:"ref"`
		State string `json:"state"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&ret); err != nil {
		t.Fatal(err)
	}
	if ret.Ref != "fcy-r1" || ret.State != "INITIATED" {
		t.Fatalf("return = %+v", ret)
	}
	rr = doHdr(t, h, http.MethodGet, "/api/v1/fcy/returns/ghost", "t1", "", staffHdr)
	if rr.Code != 404 {
		t.Fatalf("missing return status = %d, want 404", rr.Code)
	}

	// Bad input.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/fcy/returns", "t1",
		`{"ref":"","amount_cents":0}`, staffHdr)
	if rr.Code != 400 {
		t.Fatalf("bad input status = %d, want 400", rr.Code)
	}
}

// TestFCYSourceAccountBinding covers the PenCom Sep-2025 source-account
// rule: NRNOA (diaspora) / Domiciliary (resident) binding at open or
// first contribution; contributions from a different source are rejected.
func TestFCYSourceAccountBinding(t *testing.T) {
	d := newFCYDeps()
	h := d.handler()
	memberID := onboardFCYMember(t, h)
	base := "/api/v1/members/" + memberID + "/fcy"

	// Bad source type at open: 400.
	rr := doHdr(t, h, http.MethodPost, base+"/account", "t1",
		`{"source_type":"BANK","source_ref":"x"}`, staffHdr)
	if rr.Code != 400 {
		t.Fatalf("bad source open status = %d, want 400 (%s)", rr.Code, rr.Body.String())
	}
	// Open with an NRNOA binding.
	rr = doHdr(t, h, http.MethodPost, base+"/account", "t1",
		`{"source_type":"NRNOA","source_ref":"GTB-123"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("open with source status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Matching source: posted.
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":50000,"tx_id":"s1","source_type":"NRNOA","source_ref":"GTB-123"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("matching source status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Different source ref: 422 SOURCE_MISMATCH, and nothing posts.
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":50000,"tx_id":"s2","source_type":"NRNOA","source_ref":"GTB-999"}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("mismatched ref status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(fcyMemberID(memberID)); int64(bal) != 50000 {
		t.Fatalf("rejected mixed-source contribution moved money: %d", bal)
	}
	// Mixed source type (domiciliary into an NRNOA-bound account): 422.
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":50000,"tx_id":"s3","source_type":"DOMICILIARY","source_ref":"ZB-1"}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("mixed type status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	// A bound account rejects source-less contributions.
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":50000,"tx_id":"s4"}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("source-less on bound account status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}

	// Second member: unbound account; the first contribution binds it.
	m2 := onboardFCYMember(t, h)
	base2 := "/api/v1/members/" + m2 + "/fcy"
	rr = doHdr(t, h, http.MethodPost, base2+"/account", "t1", `{}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("open m2 status = %d", rr.Code)
	}
	rr = doHdr(t, h, http.MethodPost, base2+"/contributions", "t1",
		`{"amount_cents":10000,"tx_id":"b1","source_type":"DOMICILIARY","source_ref":"ZB-77"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("binding contribution status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Account struct {
			SourceType string `json:"source_type"`
			SourceRef  string `json:"source_ref"`
		} `json:"account"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Account.SourceType != "DOMICILIARY" || out.Account.SourceRef != "ZB-77" {
		t.Fatalf("bound source = %+v", out.Account)
	}
}

// TestFCYRetirementNoticeSurface covers the 1-month pre-retirement notice
// routes: withdrawal without a notice is 422, a recorded notice matures
// one month out, and an immature notice is still 422 (the matured path is
// covered by the engine tests — HTTP handlers run on wall clock).
func TestFCYRetirementNoticeSurface(t *testing.T) {
	d := newFCYDeps()
	h := d.handler()
	memberID := onboardFCYMember(t, h)
	base := "/api/v1/members/" + memberID + "/fcy"

	rr := doHdr(t, h, http.MethodPost, base+"/account", "t1", `{}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("open status = %d", rr.Code)
	}
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":100000,"tx_id":"n1"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("contribute status = %d (%s)", rr.Code, rr.Body.String())
	}

	// Retirement withdrawal without any notice: 422.
	rr = doHdr(t, h, http.MethodPost, base+"/retirement-withdrawals", "t1",
		`{"amount_cents":1000,"tx_id":"rw1"}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("no-notice withdrawal status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(fcyMemberID(memberID)); int64(bal) != 100000 {
		t.Fatalf("rejected retirement withdrawal moved money: %d", bal)
	}

	// Record the notice: 201 with a maturity one month out.
	rr = doHdr(t, h, http.MethodPost, base+"/retirement-notice", "t1", `{}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("notice status = %d (%s)", rr.Code, rr.Body.String())
	}
	var notice struct {
		MaturesAt string `json:"matures_at"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&notice); err != nil {
		t.Fatal(err)
	}
	if notice.MaturesAt == "" {
		t.Fatal("notice response must carry matures_at")
	}

	// Immature notice: still 422 (and the 6-month holding period also
	// applies to fresh accounts).
	rr = doHdr(t, h, http.MethodPost, base+"/retirement-withdrawals", "t1",
		`{"amount_cents":1000,"tx_id":"rw2"}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("immature-notice withdrawal status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance(fcyMemberID(memberID)); int64(bal) != 100000 {
		t.Fatalf("rejected withdrawal moved money: %d", bal)
	}

	// Notice on a member without an FCY account: 422.
	m2 := onboardFCYMember(t, h)
	rr = doHdr(t, h, http.MethodPost, "/api/v1/members/"+m2+"/fcy/retirement-notice", "t1", `{}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("notice without account status = %d, want 422", rr.Code)
	}
}

// TestFCYUSDReportJob covers the PenCom daily/monthly USD rendition job
// route: staff-gated, deterministic window aggregation of ledger events
// + engine balances.
func TestFCYUSDReportJob(t *testing.T) {
	d := newFCYDeps()
	h := d.handler()

	// Staff-gated.
	rr := do(t, h, http.MethodPost, "/api/v1/jobs/fcy-usd-report", "t1", `{}`)
	if rr.Code != 403 {
		t.Fatalf("unstaffed report status = %d, want 403", rr.Code)
	}

	memberID := onboardFCYMember(t, h)
	base := "/api/v1/members/" + memberID + "/fcy"
	rr = doHdr(t, h, http.MethodPost, base+"/account", "t1", `{}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("open status = %d", rr.Code)
	}
	// One NFIU-reportable inflow ($20,000).
	rr = doHdr(t, h, http.MethodPost, base+"/contributions", "t1",
		`{"amount_cents":2000000,"tx_id":"r1"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("contribute status = %d (%s)", rr.Code, rr.Body.String())
	}

	// Daily rendition for today.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/jobs/fcy-usd-report", "t1", `{}`, staffHdr)
	if rr.Code != 200 {
		t.Fatalf("daily report status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Job     string `json:"job"`
		Summary struct {
			Report struct {
				Code              string `json:"code"`
				Accounts          int    `json:"accounts"`
				InflowCount       int    `json:"inflow_count"`
				InflowCents       int64  `json:"inflow_cents"`
				NFIULodgmentCount int    `json:"nfiu_lodgment_count"`
				RetirementCents   int64  `json:"retirement_cents"`
				ContingentCents   int64  `json:"contingent_cents"`
			} `json:"report"`
			CSV string `json:"csv"`
		} `json:"summary"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Job != "fcy-usd-report" || out.Summary.Report.Code != "FCY-USD-DAILY" {
		t.Fatalf("job = %q report code = %q", out.Job, out.Summary.Report.Code)
	}
	rep := out.Summary.Report
	if rep.Accounts != 1 || rep.InflowCount != 1 || rep.InflowCents != 2000000 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.NFIULodgmentCount != 1 {
		t.Fatalf("NFIU lodgments = %+v", rep)
	}
	if rep.ContingentCents != 1200000 || rep.RetirementCents != 800000 {
		t.Fatalf("balances = %+v", rep)
	}
	if out.Summary.CSV == "" {
		t.Fatal("report must carry the deterministic CSV rendition")
	}

	// Monthly rendition validates the period shape.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/jobs/fcy-usd-report?kind=monthly&period=2026-13", "t1", `{}`, staffHdr)
	if rr.Code != 400 {
		t.Fatalf("bad monthly period status = %d, want 400", rr.Code)
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/jobs/fcy-usd-report?kind=weekly", "t1", `{}`, staffHdr)
	if rr.Code != 400 {
		t.Fatalf("bad kind status = %d, want 400", rr.Code)
	}
	// A historical daily window has no inflows but keeps closing balances.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/jobs/fcy-usd-report?kind=daily&period=2020-01-01", "t1", `{}`, staffHdr)
	if rr.Code != 200 {
		t.Fatalf("historical report status = %d (%s)", rr.Code, rr.Body.String())
	}
	var hist struct {
		Summary struct {
			Report struct {
				InflowCount     int   `json:"inflow_count"`
				RetirementCents int64 `json:"retirement_cents"`
			} `json:"report"`
		} `json:"summary"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&hist); err != nil {
		t.Fatal(err)
	}
	if hist.Summary.Report.InflowCount != 0 || hist.Summary.Report.RetirementCents != 800000 {
		t.Fatalf("historical report = %+v", hist.Summary.Report)
	}
}

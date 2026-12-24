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

	// Contribute $20,000 (> $10,000 threshold → NFIU reportable), 60/40.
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
	if contrib.Account.RetirementCents != 1200000 || contrib.Account.ContingentCents != 800000 {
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

package main

// Wave 15 (Track A) RBBRFA route tests — light HTTP coverage over the
// process-singleton engine (unique tenants per run isolate state): fund
// open (one per employer), staff gating, allocation idempotency-by-ref,
// the redemption balance guard and the PenCom-style quarterly report with
// the fail-closed "liability unverified" projection (Track B's
// LiabilitySource seam is intentionally unwired in this service).

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/rbbrfa"
)

func rbbrfaTenant(prefix string) string { return annuityTenant(prefix) }

func TestRBBRFARoutes(t *testing.T) {
	h := newTestDeps().handler()
	tenant := rbbrfaTenant("rbbrfa")
	emp := "emp-state"

	// Staff open the fund; members may not.
	memberHdr := map[string]string{"X-Actor": "some-member"}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/bond-funds", tenant,
		`{"employer_id":"`+emp+`"}`, memberHdr); rr.Code != 403 {
		t.Fatalf("member open = %d, want 403", rr.Code)
	}
	rr := doHdr(t, h, http.MethodPost, "/api/v1/bond-funds", tenant,
		`{"employer_id":"`+emp+`"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("open = %d (%s)", rr.Code, rr.Body.String())
	}
	var opened struct {
		Fund rbbrfa.Fund `json:"fund"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Fund.Status != rbbrfa.FundOpen || opened.Fund.EmployerID != emp {
		t.Fatalf("unexpected fund %+v", opened.Fund)
	}
	// One fund per employer: second open is a conflict.
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/bond-funds", tenant,
		`{"employer_id":"`+emp+`"}`, staffHdr); rr.Code != 409 {
		t.Fatalf("re-open = %d, want 409", rr.Code)
	}
	// List shows the fund.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/bond-funds", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("list = %d", rr.Code)
	}
	var list struct {
		Funds []rbbrfa.Fund `json:"funds"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Funds) != 1 {
		t.Fatalf("list decode: %v %+v", err, list)
	}

	// Allocation: idempotent by ref (replay returns duplicate, no
	// double-fund).
	allocBody := `{"source":"APPROPRIATION","amount_kobo":500000000,"ref":"app-2026-q1"}`
	rr = doHdr(t, h, http.MethodPost, "/api/v1/bond-funds/"+emp+"/allocations", tenant, allocBody, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("allocate = %d (%s)", rr.Code, rr.Body.String())
	}
	var ar struct {
		Allocation rbbrfa.Allocation `json:"allocation"`
		Duplicate  bool              `json:"duplicate"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ar); err != nil {
		t.Fatal(err)
	}
	if ar.Duplicate || ar.Allocation.LedgerRef != "rbbrfa-alloc:"+tenant+"|app-2026-q1" {
		t.Fatalf("unexpected allocation %+v", ar)
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/bond-funds/"+emp+"/allocations", tenant, allocBody, staffHdr)
	if rr.Code != 200 {
		t.Fatalf("replayed allocation = %d, want 200", rr.Code)
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ar); err != nil || !ar.Duplicate {
		t.Fatalf("replay not flagged duplicate: %v %+v", err, ar)
	}
	// Bad source / non-positive amount are 422.
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/bond-funds/"+emp+"/allocations", tenant,
		`{"source":"MAGIC","amount_kobo":1,"ref":"r-bad"}`, staffHdr); rr.Code != 422 {
		t.Fatalf("bad source = %d, want 422", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/bond-funds/"+emp+"/allocations", tenant,
		`{"source":"OTHER","amount_kobo":0,"ref":"r-zero"}`, staffHdr); rr.Code != 422 {
		t.Fatalf("zero amount = %d, want 422", rr.Code)
	}

	// Redemption: overdraw is fail-closed 422 INSUFFICIENT_FUND_BALANCE;
	// an in-balance redemption posts and returns the ledger ref.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/bond-funds/"+emp+"/redemptions", tenant,
		`{"member_id":"m-1","accrued_right_ref":"acr-1","amount_kobo":600000000}`, staffHdr)
	if rr.Code != 422 {
		t.Fatalf("overdraw = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	var ebody struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ebody); err != nil || ebody.Code != "INSUFFICIENT_FUND_BALANCE" {
		t.Fatalf("overdraw error body: %v %s", err, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/bond-funds/"+emp+"/redemptions", tenant,
		`{"member_id":"m-1","accrued_right_ref":"acr-1","amount_kobo":200000000}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("redeem = %d (%s)", rr.Code, rr.Body.String())
	}
	var red struct {
		Redemption rbbrfa.Redemption `json:"redemption"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &red); err != nil {
		t.Fatal(err)
	}
	if red.Redemption.LedgerRef != "rbbrfa-redeem:"+tenant+"|"+red.Redemption.ID {
		t.Fatalf("unexpected redemption %+v", red.Redemption)
	}

	// Status: balance reflects the money moves; the liability seam is
	// unwired so the ratio is null with the fail-closed note.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/bond-funds/"+emp, tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var st struct {
		Status rbbrfa.StatusView `json:"status"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Status.BalanceKobo != 300000000 || st.Status.TotalAllocatedKobo != 500000000 ||
		st.Status.TotalRedeemedKobo != 200000000 {
		t.Fatalf("status totals wrong: %+v", st.Status)
	}
	if st.Status.LiabilityVerified || st.Status.FundedRatioMille != nil ||
		st.Status.OutstandingLiability != nil {
		t.Fatalf("unwired liability must project null: %+v", st.Status)
	}
	if st.Status.LiabilityNote == "" {
		t.Fatal("fail-closed liability note missing")
	}
	// Unknown employer is 404.
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/bond-funds/emp-404", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown employer status = %d, want 404", rr.Code)
	}

	// PenCom-style quarterly report.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/bond-funds/"+emp+"/report", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("report = %d (%s)", rr.Code, rr.Body.String())
	}
	var rep struct {
		Report struct {
			EmployerID              string           `json:"employer_id"`
			Quarter                 string           `json:"quarter"`
			AllocationsBySourceKobo map[string]int64 `json:"allocations_by_source_kobo"`
			AllocationsInQuarter    int              `json:"allocations_in_quarter"`
			RedemptionsInQuarter    int              `json:"redemptions_in_quarter"`
			BalanceKobo             int64            `json:"balance_kobo"`
			LiabilityVerified       bool             `json:"liability_verified"`
			FundedRatioMille        *int             `json:"funded_ratio_mille"`
			Underfunded             bool             `json:"underfunded"`
			LiabilityNote           string           `json:"liability_note"`
		} `json:"report"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	rp := rep.Report
	if rp.EmployerID != emp || rp.Quarter == "" || rp.AllocationsInQuarter != 1 ||
		rp.RedemptionsInQuarter != 1 || rp.BalanceKobo != 300000000 ||
		rp.AllocationsBySourceKobo["APPROPRIATION"] != 500000000 {
		t.Fatalf("report wrong: %+v", rp)
	}
	if rp.LiabilityVerified || rp.FundedRatioMille != nil || rp.Underfunded || rp.LiabilityNote == "" {
		t.Fatalf("report must fail closed on unwired liability: %+v", rp)
	}
	// A malformed quarter is 400.
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/bond-funds/"+emp+"/report?quarter=banana", tenant, "", staffHdr); rr.Code != 400 {
		t.Fatalf("bad quarter = %d, want 400", rr.Code)
	}
}

func TestRBBRFAQuarterParse(t *testing.T) {
	n := time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC)
	start, end, err := rbbrfaQuarter("", n)
	if err != nil {
		t.Fatal(err)
	}
	if start.Month() != 1 || end.Month() != 4 {
		t.Fatalf("current quarter window wrong: %v..%v", start, end)
	}
	start, end, err = rbbrfaQuarter("2026Q3", n)
	if err != nil {
		t.Fatal(err)
	}
	if start.Month() != 7 || end.Month() != 10 || start.Year() != 2026 {
		t.Fatalf("2026Q3 window wrong: %v..%v", start, end)
	}
	for _, bad := range []string{"banana", "2026Q0", "2026Q5", "1999Q1"} {
		if _, _, err := rbbrfaQuarter(bad, n); err == nil {
			t.Fatalf("quarter %q should be rejected", bad)
		}
	}
}

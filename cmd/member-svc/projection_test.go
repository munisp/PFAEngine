package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// onboardMember creates one KYC-verified member and returns its ID.
func onboardMemberC(t *testing.T, h http.Handler, body string) string {
	t.Helper()
	rr := do(t, h, http.MethodPost, "/api/v1/members", "t1", body)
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

type projectionBody struct {
	SustainableMonthly int64 `json:"sustainable_monthly_kobo"`
	DepletionAge       int   `json:"depletion_age"`
	Assumptions        struct {
		RealReturnBps       int64 `json:"real_return_bps"`
		InflationBps        int64 `json:"inflation_bps"`
		LifeExpectancyYears int   `json:"life_expectancy_years"`
	} `json:"assumptions"`
	Projection []struct {
		Year       int   `json:"year"`
		Age        int   `json:"age"`
		Balance    int64 `json:"balance_kobo"`
		AnnualDraw int64 `json:"annual_draw_kobo"`
	} `json:"projection"`
}

func decodeProjection(t *testing.T, rr *httptest.ResponseRecorder) projectionBody {
	t.Helper()
	var out projectionBody
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRetirementProjectionScoping(t *testing.T) {
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Pro Jection","dob":"1990-06-01","nin":"12345678902","phone":"+2348000000001"}`)
	path := "/api/v1/members/" + memberID + "/retirement-projection?years=10&monthly_contrib_kobo=500000"

	// Self (dev-bridge subject == member id): 200.
	rr := doHdr(t, h, http.MethodGet, path, "t1", "", map[string]string{"X-Actor": memberID})
	if rr.Code != 200 {
		t.Fatalf("self status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Staff: 200.
	rr = doHdr(t, h, http.MethodGet, path, "t1", "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("staff status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Another member: 403.
	rr = doHdr(t, h, http.MethodGet, path, "t1", "", map[string]string{"X-Actor": "someone-else"})
	if rr.Code != 403 {
		t.Fatalf("other-member status = %d, want 403", rr.Code)
	}
	// Unknown member: 404.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/members/nope/retirement-projection?years=10", "t1", "", staffHdr)
	if rr.Code != 404 {
		t.Fatalf("unknown status = %d, want 404", rr.Code)
	}
	// Missing years: 400.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/members/"+memberID+"/retirement-projection", "t1", "", staffHdr)
	if rr.Code != 400 {
		t.Fatalf("no-years status = %d, want 400", rr.Code)
	}
}

func TestRetirementProjectionBody(t *testing.T) {
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Pro Jection","dob":"1990-06-01","nin":"12345678903","phone":"+2348000000002"}`)
	path := "/api/v1/members/" + memberID + "/retirement-projection?years=10&monthly_contrib_kobo=500000"

	a := decodeProjection(t, doHdr(t, h, http.MethodGet, path, "t1", "", staffHdr))
	// Documented defaults: 2% real, 15% inflation, horizon anchored at 75.
	if a.Assumptions.RealReturnBps != 200 || a.Assumptions.InflationBps != 1500 {
		t.Fatalf("assumptions = %+v", a.Assumptions)
	}
	// Deterministic: identical request → identical body.
	b := decodeProjection(t, doHdr(t, h, http.MethodGet, path, "t1", "", staffHdr))
	if a.SustainableMonthly != b.SustainableMonthly || a.DepletionAge != b.DepletionAge ||
		len(a.Projection) != len(b.Projection) {
		t.Fatal("projection not deterministic")
	}
	// 10 accumulation years + horizon drawdown rows; contributions alone
	// (balance starts at 0) must produce a positive sustainable pension.
	wantRows := 10 + a.Assumptions.LifeExpectancyYears
	if len(a.Projection) != wantRows {
		t.Fatalf("rows = %d, want %d", len(a.Projection), wantRows)
	}
	if a.SustainableMonthly <= 0 {
		t.Fatalf("sustainable monthly = %d, want > 0", a.SustainableMonthly)
	}
	if a.Projection[0].AnnualDraw != 0 {
		t.Fatalf("accumulation row carries draw: %+v", a.Projection[0])
	}
	if a.Projection[9].Age != a.Projection[0].Age+9 {
		t.Fatalf("ages not sequential: %+v ... %+v", a.Projection[0], a.Projection[9])
	}
	// Drawdown rows draw the sustainable amount and never go negative.
	for _, row := range a.Projection[10:] {
		if row.AnnualDraw <= 0 || row.Balance < 0 {
			t.Fatalf("bad drawdown row: %+v", row)
		}
	}
	if a.DepletionAge < a.Projection[len(a.Projection)-1].Age {
		t.Fatalf("depletion age %d beyond last row %+v", a.DepletionAge, a.Projection[len(a.Projection)-1])
	}
}

func TestRetirementProjectionBadDOB(t *testing.T) {
	h := newTestDeps().handler()
	// DOB omitted → unparseable → 422 BAD_DOB.
	memberID := onboardMemberC(t, h,
		`{"full_name":"No Dob","nin":"12345678904","phone":"+2348000000003"}`)
	rr := doHdr(t, h, http.MethodGet,
		"/api/v1/members/"+memberID+"/retirement-projection?years=5", "t1", "", staffHdr)
	if rr.Code != 422 {
		t.Fatalf("status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
}

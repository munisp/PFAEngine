package main

// Wave 15 (Track B): accrued-rights valuation routes — batch create with
// the ASSUMED-MODEL factor math, dual-control review/submit lifecycle,
// redemption hook + over-redeem 422, the fail-closed Outstanding seam,
// and the bond-documentation CSV export. Unique tenants keep tests robust
// against the process-wide accrued engine singleton and shared-DB runs.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/accrued"
	"github.com/munisp/pfaengine/internal/money"
)

// accruedTenant returns a per-test tenant id.
func accruedTenant(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// staffActor builds staff headers attributed to a named actor (the
// dual-control identity stamped on lifecycle transitions).
func staffActor(actor string) map[string]string {
	return map[string]string{"X-Actor-Role": "STAFF", "X-Actor": actor}
}

// accruedCreateBody is a valid two-member valuation batch (2% accrual,
// 10% escalation, 15% discount, retire 60, horizon 75).
func accruedCreateBody(employer string) string {
	return fmt.Sprintf(`{"employer_id":%q,"notes":"DB transition batch","params":{`+
		`"accrual_rate_mille":20,"salary_escalation_bps":1000,"discount_bps":1500,`+
		`"retirement_age":60,"life_expectancy_years":75},"rows":[`+
		`{"member_ref":"M-001","dob":"1980-01-01","hire_date":"2000-01-01",`+
		`"transition_date":"2020-01-01","terminal_annual_salary_kobo":12000000},`+
		`{"member_ref":"M-002","dob":"1960-01-01","hire_date":"1995-01-01",`+
		`"transition_date":"2020-01-01","terminal_annual_salary_kobo":6000000}]}`, employer)
}

// accruedRunBody is the create-response envelope.
type accruedRunBody struct {
	Run                     accrued.Run     `json:"run"`
	Rights                  []accrued.Right `json:"rights"`
	ActuarialReviewRequired bool            `json:"actuarial_review_required"`
}

// accruedCreate posts a valuation batch and returns the decoded run.
func accruedCreate(t *testing.T, h http.Handler, tenant, employer string) accruedRunBody {
	t.Helper()
	rr := doHdr(t, h, http.MethodPost, "/api/v1/accrued/valuations", tenant,
		accruedCreateBody(employer), staffActor("ada"))
	if rr.Code != 201 {
		t.Fatalf("create = %d (%s)", rr.Code, rr.Body.String())
	}
	var out accruedRunBody
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// accruedLifecycle drives a run COMPUTED -> REVIEWED -> SUBMITTED.
func accruedLifecycle(t *testing.T, h http.Handler, tenant, runID string) {
	t.Helper()
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+runID+"/review", tenant, "", staffActor("bello")); rr.Code != 200 {
		t.Fatalf("review = %d (%s)", rr.Code, rr.Body.String())
	}
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+runID+"/submit", tenant, "", staffActor("ada")); rr.Code != 200 {
		t.Fatalf("submit = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestAccruedValuationCreateAndGet(t *testing.T) {
	h := newTestDeps().handler()
	tenant := accruedTenant("acr-create")

	created := accruedCreate(t, h, tenant, "emp-1")
	if !created.ActuarialReviewRequired {
		t.Fatal("actuarial_review_required must be true")
	}
	run := created.Run
	if run.Status != accrued.StatusComputed || run.Members != 2 || run.ComputedBy != "ada" {
		t.Fatalf("run = %+v", run)
	}
	// Hand-computed rights (see internal/accrued tests):
	// M-001: T=20, 20y service → 21,130,239; M-002: T=0 boundary, 25y
	// service → 32,130,069. Total 53,260,308.
	if len(created.Rights) != 2 {
		t.Fatalf("rights = %+v", created.Rights)
	}
	if run.TotalAccruedKobo != 53_260_308 {
		t.Fatalf("total = %d, want 53260308", run.TotalAccruedKobo)
	}
	for _, right := range created.Rights {
		if right.RunID != run.ID {
			t.Fatalf("right not bound to run: %+v", right)
		}
	}

	// List + get (with per-member rows) both carry the review flag.
	rr := doHdr(t, h, http.MethodGet, "/api/v1/accrued/valuations", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("list = %d", rr.Code)
	}
	var list struct {
		Runs []accrued.Run `json:"runs"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Runs) != 1 || list.Runs[0].ID != run.ID {
		t.Fatalf("list runs = %+v", list.Runs)
	}
	rr = doHdr(t, h, http.MethodGet, "/api/v1/accrued/valuations/"+run.ID, tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("get = %d", rr.Code)
	}
	var detail accruedRunBody
	if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Rights) != 2 || !detail.ActuarialReviewRequired {
		t.Fatalf("detail = %+v", detail)
	}
	// Unknown run 404.
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/accrued/valuations/avr-404", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown get = %d, want 404", rr.Code)
	}
	// Members may not touch the register.
	memberHdr := map[string]string{"X-Actor": "some-member"}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/accrued/valuations", tenant,
		accruedCreateBody("emp-2"), memberHdr); rr.Code != 403 {
		t.Fatalf("member create = %d, want 403", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/accrued/valuations", tenant, "", memberHdr); rr.Code != 403 {
		t.Fatalf("member list = %d, want 403", rr.Code)
	}
}

func TestAccruedValuationValidationRoutes(t *testing.T) {
	h := newTestDeps().handler()
	tenant := accruedTenant("acr-valid")

	// discount == escalation → net rate 0 → fail-closed 422 (never a
	// silent floor).
	netZero := `{"employer_id":"emp-1","params":{"accrual_rate_mille":20,` +
		`"salary_escalation_bps":1500,"discount_bps":1500,"retirement_age":60,` +
		`"life_expectancy_years":75},"rows":[{"member_ref":"M","dob":"1980-01-01",` +
		`"hire_date":"2000-01-01","transition_date":"2020-01-01",` +
		`"terminal_annual_salary_kobo":12000000}]}`
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/accrued/valuations", tenant, netZero, staffHdr); rr.Code != 422 {
		t.Fatalf("net-zero = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	// Bad date format → 400.
	badDate := `{"employer_id":"emp-1","params":{"accrual_rate_mille":20,` +
		`"salary_escalation_bps":1000,"discount_bps":1500,"retirement_age":60,` +
		`"life_expectancy_years":75},"rows":[{"member_ref":"M","dob":"19800101",` +
		`"hire_date":"2000-01-01","transition_date":"2020-01-01",` +
		`"terminal_annual_salary_kobo":12000000}]}`
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/accrued/valuations", tenant, badDate, staffHdr); rr.Code != 400 {
		t.Fatalf("bad date = %d, want 400", rr.Code)
	}
	// Missing employer → 422.
	noEmployer := `{"params":{"accrual_rate_mille":20,"salary_escalation_bps":1000,` +
		`"discount_bps":1500,"retirement_age":60,"life_expectancy_years":75},` +
		`"rows":[{"member_ref":"M","dob":"1980-01-01","hire_date":"2000-01-01",` +
		`"transition_date":"2020-01-01","terminal_annual_salary_kobo":12000000}]}`
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/accrued/valuations", tenant, noEmployer, staffHdr); rr.Code != 422 {
		t.Fatalf("no employer = %d, want 422", rr.Code)
	}
}

func TestAccruedDualControlRoutes(t *testing.T) {
	h := newTestDeps().handler()
	tenant := accruedTenant("acr-dual")
	run := accruedCreate(t, h, tenant, "emp-1").Run

	// The computer cannot review their own run (dual control, 422).
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/review", tenant, "", staffActor("ada")); rr.Code != 422 {
		t.Fatalf("self-review = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
	// Submit before review → 409.
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/submit", tenant, "", staffActor("bello")); rr.Code != 409 {
		t.Fatalf("early submit = %d, want 409", rr.Code)
	}
	// A different reviewer signs off.
	rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/review", tenant, "", staffActor("bello"))
	if rr.Code != 200 {
		t.Fatalf("review = %d (%s)", rr.Code, rr.Body.String())
	}
	var reviewed struct {
		Run accrued.Run `json:"run"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &reviewed); err != nil {
		t.Fatal(err)
	}
	if reviewed.Run.Status != accrued.StatusReviewed || reviewed.Run.ReviewedBy != "bello" ||
		reviewed.Run.ReviewedAt == nil {
		t.Fatalf("reviewed run = %+v", reviewed.Run)
	}
	// Submit → terminal; re-review after submit → 409; re-submit
	// idempotent.
	rr = doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/submit", tenant, "", staffActor("ada"))
	if rr.Code != 200 {
		t.Fatalf("submit = %d (%s)", rr.Code, rr.Body.String())
	}
	var submitted struct {
		Run accrued.Run `json:"run"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	if submitted.Run.Status != accrued.StatusSubmitted || submitted.Run.SubmittedAt == nil {
		t.Fatalf("submitted run = %+v", submitted.Run)
	}
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/review", tenant, "", staffActor("chi")); rr.Code != 409 {
		t.Fatalf("review after submit = %d, want 409", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/submit", tenant, "", staffActor("ada")); rr.Code != 200 {
		t.Fatalf("re-submit = %d, want idempotent 200", rr.Code)
	}
}

func TestAccruedRedeemAndOutstandingRoutes(t *testing.T) {
	h := newTestDeps().handler()
	tenant := accruedTenant("acr-redeem")
	run := accruedCreate(t, h, tenant, "emp-1").Run

	// Outstanding fails closed with no SUBMITTED run: 404, never a
	// silent zero.
	if rr := doHdr(t, h, http.MethodGet,
		"/api/v1/accrued/outstanding?employer_id=emp-1", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("pre-submit outstanding = %d, want 404", rr.Code)
	}
	// Redemption before submission → 409.
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/redeem", tenant,
		`{"member_ref":"M-001","amount_kobo":1}`, staffHdr); rr.Code != 409 {
		t.Fatalf("pre-submit redeem = %d, want 409", rr.Code)
	}
	accruedLifecycle(t, h, tenant, run.ID)

	// Outstanding = the submitted total (53,260,308).
	rr := doHdr(t, h, http.MethodGet,
		"/api/v1/accrued/outstanding?employer_id=emp-1", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("outstanding = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		EmployerID      string     `json:"employer_id"`
		OutstandingKobo money.Kobo `json:"outstanding_kobo"`
		Review          bool       `json:"actuarial_review_required"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.OutstandingKobo != 53_260_308 || out.EmployerID != "emp-1" || !out.Review {
		t.Fatalf("outstanding = %+v", out)
	}

	// Redeem part of M-001 → outstanding nets down by the same amount.
	rr = doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/redeem", tenant,
		`{"member_ref":"M-001","amount_kobo":130239}`, staffHdr)
	if rr.Code != 200 {
		t.Fatalf("redeem = %d (%s)", rr.Code, rr.Body.String())
	}
	var redeemed struct {
		Right accrued.Right `json:"right"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &redeemed); err != nil {
		t.Fatal(err)
	}
	if redeemed.Right.RedeemedKobo != 130_239 || redeemed.Right.Remaining() != 21_000_000 {
		t.Fatalf("redeemed right = %+v", redeemed.Right)
	}
	// Over-redeem → 422, nothing applied.
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/redeem", tenant,
		`{"member_ref":"M-001","amount_kobo":21000001}`, staffHdr); rr.Code != 422 {
		t.Fatalf("over-redeem = %d, want 422", rr.Code)
	}
	rr = doHdr(t, h, http.MethodGet,
		"/api/v1/accrued/outstanding?employer_id=emp-1", tenant, "", staffHdr)
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.OutstandingKobo != 53_260_308-130_239 {
		t.Fatalf("netted outstanding = %d, want %d",
			out.OutstandingKobo, 53_260_308-130_239)
	}
	// Unknown member / missing employer param.
	if rr := doHdr(t, h, http.MethodPost,
		"/api/v1/accrued/valuations/"+run.ID+"/redeem", tenant,
		`{"member_ref":"M-404","amount_kobo":1}`, staffHdr); rr.Code != 404 {
		t.Fatalf("unknown member redeem = %d, want 404", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodGet,
		"/api/v1/accrued/outstanding", tenant, "", staffHdr); rr.Code != 400 {
		t.Fatalf("missing employer_id = %d, want 400", rr.Code)
	}
}

func TestAccruedExportCSV(t *testing.T) {
	h := newTestDeps().handler()
	tenant := accruedTenant("acr-export")
	run := accruedCreate(t, h, tenant, "emp-1").Run
	accruedLifecycle(t, h, tenant, run.ID)

	rr := doHdr(t, h, http.MethodGet,
		"/api/v1/accrued/valuations/"+run.ID+"/export", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("export = %d (%s)", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if cd := rr.Header().Get("Content-Disposition"); !strings.Contains(cd, "accrued-"+run.ID+".csv") {
		t.Fatalf("content-disposition = %q", cd)
	}
	lines := strings.Split(strings.TrimSpace(rr.Body.String()), "\n")
	if len(lines) != 3 { // header + 2 members
		t.Fatalf("csv lines = %d (%q)", len(lines), rr.Body.String())
	}
	wantHeader := "member_ref,dob,hire_date,transition_date,service_years_mille," +
		"terminal_annual_salary_kobo,annual_pension_kobo,accrued_kobo,redeemed_kobo," +
		"annuity_factor_mille,escalation_factor_mille,discount_factor_mille"
	if lines[0] != wantHeader {
		t.Fatalf("header = %q, want %q", lines[0], wantHeader)
	}
	// Rows are ordered by member_ref with the hand-computed values.
	wantM1 := "M-001,1980-01-01,2000-01-01,2020-01-01,20000,12000000,4800000,21130239,0,10710,6727,61"
	if lines[1] != wantM1 {
		t.Fatalf("row 1 = %q, want %q", lines[1], wantM1)
	}
	wantM2 := "M-002,1960-01-01,1995-01-01,2020-01-01,25000,6000000,3000000,32130069,0,10710,1000,1000"
	if lines[2] != wantM2 {
		t.Fatalf("row 2 = %q, want %q", lines[2], wantM2)
	}
	// Unknown run 404.
	if rr := doHdr(t, h, http.MethodGet,
		"/api/v1/accrued/valuations/avr-404/export", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown export = %d, want 404", rr.Code)
	}
}

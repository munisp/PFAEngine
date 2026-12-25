package main

// Wave 12 (Track B) group-life route tests: staff gating, registration
// (auto-supersede), certificate verification, the statutory 3x coverage
// check with and without payroll data, and the COMPLIANT→WATCH compliance
// effect when the register shows a lapsed policy.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/money"
)

// glTestTenant keeps the route tests off any shared register state (the
// engine is a package-level singleton).
const glTestTenant = "t-glrt"

func glMux() http.Handler {
	mux := http.NewServeMux()
	registerGroupLife(mux)
	return appx.TenantMiddleware(mux)
}

func seedGLEmployer(id, compliance string) {
	mu.Lock()
	employers[id] = &Employer{ID: id, TenantID: glTestTenant, Name: "GL Test Ltd", Compliance: compliance, RegisteredAt: time.Now().UTC()}
	mu.Unlock()
}

func glDo(t *testing.T, h http.Handler, method, path, actor, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", glTestTenant)
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func glBody(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func glPolicyBody(policyNo string, coverage, premium int64) string {
	return glBody(map[string]any{
		"insurer_name": "Leadway Assurance", "insurer_licence": "NAICOM-042",
		"policy_number": policyNo, "coverage_kobo": coverage, "premium_kobo": premium,
		"employees_covered": 42,
		"starts_on":         "2026-01-01", "expires_on": "2027-12-31",
		"evidence_ref": "doc-cert-1",
	})
}

func TestGroupLifeStaffGating(t *testing.T) {
	h := glMux()
	seedGLEmployer("emp-gl-gate", "COMPLIANT")
	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/employers/emp-gl-gate/group-life"},
		{"GET", "/v1/employers/emp-gl-gate/group-life"},
		{"POST", "/v1/employers/emp-gl-gate/group-life/glp-1/verify"},
		{"GET", "/v1/employers/emp-gl-gate/group-life/coverage"},
	} {
		rr := glDo(t, h, tc.method, tc.path, "", "")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s %s without X-Actor = %d, want 403", tc.method, tc.path, rr.Code)
		}
	}
}

func TestGroupLifeRegisterAndHistory(t *testing.T) {
	h := glMux()
	seedGLEmployer("emp-gl-reg", "COMPLIANT")

	// Unknown employer 404s.
	rr := glDo(t, h, "POST", "/v1/employers/emp-gl-missing/group-life", "staff-1", glPolicyBody("GL-1", 100, 10))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown employer = %d", rr.Code)
	}
	// Unpaid premium rejects (PRA s.4(5): premium paid at commencement).
	rr = glDo(t, h, "POST", "/v1/employers/emp-gl-reg/group-life", "staff-1", glPolicyBody("GL-1", 100, 0))
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("zero premium = %d (%s)", rr.Code, rr.Body.String())
	}
	// Register.
	rr = glDo(t, h, "POST", "/v1/employers/emp-gl-reg/group-life", "staff-1", glPolicyBody("GL-2026-001", 360_000_000, 1_200_000))
	if rr.Code != http.StatusCreated {
		t.Fatalf("register = %d (%s)", rr.Code, rr.Body.String())
	}
	var created struct {
		Policy     grouplife.Policy  `json:"policy"`
		Superseded *grouplife.Policy `json:"superseded"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Policy.Status != grouplife.Active || created.Superseded != nil || created.Policy.EvidenceRef != "doc-cert-1" {
		t.Fatalf("created = %+v", created)
	}
	// Replacement auto-supersedes (history retained).
	rr = glDo(t, h, "POST", "/v1/employers/emp-gl-reg/group-life", "staff-1", glPolicyBody("GL-2026-002", 400_000_000, 1_300_000))
	if rr.Code != http.StatusCreated {
		t.Fatalf("replace = %d (%s)", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Superseded == nil || created.Superseded.Status != grouplife.Superseded ||
		created.Superseded.SupersededBy != created.Policy.ID {
		t.Fatalf("supersede = %+v", created)
	}

	// Register view: current + history.
	rr = glDo(t, h, "GET", "/v1/employers/emp-gl-reg/group-life", "staff-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("get = %d", rr.Code)
	}
	var got struct {
		Current *grouplife.Policy  `json:"current"`
		History []grouplife.Policy `json:"history"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Current == nil || got.Current.PolicyNumber != "GL-2026-002" || len(got.History) != 2 {
		t.Fatalf("history = %+v", got)
	}

	// Staff verification of the ACTIVE certificate document.
	rr = glDo(t, h, "POST", "/v1/employers/emp-gl-reg/group-life/"+got.Current.ID+"/verify", "staff-2", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("verify = %d (%s)", rr.Code, rr.Body.String())
	}
	var verified struct {
		Policy grouplife.Policy `json:"policy"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &verified); err != nil {
		t.Fatal(err)
	}
	if verified.Policy.VerifiedBy != "staff-2" || verified.Policy.VerifiedAt == nil {
		t.Fatalf("verified = %+v", verified.Policy)
	}
	// Verifying the SUPERSEDED policy conflicts.
	rr = glDo(t, h, "POST", "/v1/employers/emp-gl-reg/group-life/"+created.Superseded.ID+"/verify", "staff-2", "")
	if rr.Code != http.StatusConflict {
		t.Fatalf("verify superseded = %d", rr.Code)
	}
}

// fakeEmolument is the coverage-route emolument-source test double.
type fakeEmolument struct {
	total money.Kobo
	has   bool
}

func (f fakeEmolument) AnnualEmolumentKobo(_ context.Context, _, _ string) (money.Kobo, bool, error) {
	return f.total, f.has, nil
}

func TestGroupLifeCoverage(t *testing.T) {
	h := glMux()
	seedGLEmployer("emp-gl-cov", "COMPLIANT")
	defer func() { glEmolumentSource = nil }()

	// No payroll source configured: honest fail-closed data_gap.
	glEmolumentSource = nil
	rr := glDo(t, h, "GET", "/v1/employers/emp-gl-cov/group-life/coverage", "staff-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("coverage = %d", rr.Code)
	}
	var res struct {
		Covered    bool       `json:"covered"`
		Required   money.Kobo `json:"required_kobo"`
		Shortfall  money.Kobo `json:"shortfall_kobo"`
		DataGap    bool       `json:"data_gap"`
		Emolument  money.Kobo `json:"annual_emolument_kobo"`
		Compliance string     `json:"compliance_state"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Covered || !res.DataGap || res.Required != 0 {
		t.Fatalf("data-gap coverage = %+v", res)
	}

	// With payroll data: 3x rule decides. Cover ₦400m vs 3x₦120m=₦360m →
	// covered; 3x₦150m=₦450m → shortfall ₦50m.
	if _, _, err := glEngine.RegisterPolicy(glTestTenant, grouplife.RegisterPolicyInput{
		EmployerID: "emp-gl-cov", InsurerName: "Leadway", PolicyNumber: "GL-COV-1",
		CoverageKobo: money.NGN(400_000_000), PremiumKobo: money.NGN(1_000_000),
		EmployeesCovered: 10, StartsOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresOn: time.Now().UTC().AddDate(1, 0, 0),
	}); err != nil {
		t.Fatal(err)
	}
	glEmolumentSource = fakeEmolument{total: money.NGN(120_000_000), has: true}
	rr = glDo(t, h, "GET", "/v1/employers/emp-gl-cov/group-life/coverage", "staff-1", "")
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Covered || res.DataGap || res.Required != money.NGN(360_000_000) || res.Shortfall != 0 {
		t.Fatalf("covered = %+v", res)
	}
	glEmolumentSource = fakeEmolument{total: money.NGN(150_000_000), has: true}
	rr = glDo(t, h, "GET", "/v1/employers/emp-gl-cov/group-life/coverage", "staff-1", "")
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Covered || res.Shortfall != money.NGN(50_000_000) {
		t.Fatalf("shortfall = %+v", res)
	}
}

func TestGroupLifeComplianceEffect(t *testing.T) {
	h := glMux()
	seedGLEmployer("emp-gl-fx", "COMPLIANT")
	// Register + lapse the policy (as the member-svc sweep would).
	if _, _, err := glEngine.RegisterPolicy(glTestTenant, grouplife.RegisterPolicyInput{
		EmployerID: "emp-gl-fx", InsurerName: "Leadway", PolicyNumber: "GL-FX-1",
		CoverageKobo: money.NGN(400_000_000), PremiumKobo: money.NGN(1_000_000),
		EmployeesCovered: 10, StartsOn: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresOn: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	glEngine.ExpireSweep(glTestTenant, time.Now().UTC())

	// The read path realises the degradation COMPLIANT→WATCH.
	rr := glDo(t, h, "GET", "/v1/employers/emp-gl-fx/group-life", "staff-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("get = %d", rr.Code)
	}
	mu.Lock()
	state := employers["emp-gl-fx"].Compliance
	mu.Unlock()
	if state != "WATCH" {
		t.Fatalf("compliance = %s, want WATCH", state)
	}
	// DEFAULTING stays manual: untouched by the effect.
	seedGLEmployer("emp-gl-fx", "DEFAULTING")
	glDo(t, h, "GET", "/v1/employers/emp-gl-fx/group-life", "staff-1", "")
	mu.Lock()
	state = employers["emp-gl-fx"].Compliance
	mu.Unlock()
	if state != "DEFAULTING" {
		t.Fatalf("DEFAULTING must stay manual, got %s", state)
	}
}

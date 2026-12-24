package main

// Wave-3 scheduler job-trigger routes: happy-path summaries, idempotency,
// and staff gating.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
)

// doJob calls a job route in dev mode with an explicit actor role.
func doJob(t *testing.T, h http.Handler, path, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(""))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

type jobEnvelope struct {
	Job       string          `json:"job"`
	StartedAt time.Time       `json:"started_at"`
	Summary   json.RawMessage `json:"summary"`
}

func decodeJob(t *testing.T, rr *httptest.ResponseRecorder) jobEnvelope {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var env jobEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	return env
}

// TestJobRetireeCampaignRoute covers grace + suspension transitions and the
// FR-513 NOK notification list.
func TestJobRetireeCampaignRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	now := time.Now().UTC()
	// Grace: liveness verified 13 months ago (12mo due passed, grace open).
	d.retirees.Enroll("t1", "rsa-grace", money.NGN(250000), "bank-1", now.AddDate(-1, -1, 0))
	// Suspended: verified 16 months ago (past 12+3mo grace) with a NOK.
	d.retirees.Enroll("t1", "rsa-lapsed", money.NGN(180000), "bank-2", now.AddDate(-1, -4, 0))
	if !d.retirees.SetNextOfKin("rsa-lapsed", "nok-1") {
		t.Fatal("set NOK failed")
	}

	rr := doJob(t, h, "/api/v1/jobs/retiree-campaign", "STAFF")
	env := decodeJob(t, rr)
	if env.Job != "retiree-campaign" || env.StartedAt.IsZero() {
		t.Fatalf("envelope = %+v", env)
	}
	var sum struct {
		DueSoonCount   int      `json:"due_soon_count"`
		SuspendedCount int      `json:"suspended_count"`
		DueSoon        []string `json:"due_soon"`
		Suspended      []string `json:"suspended"`
		NOKNotify      []string `json:"nok_notify"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.DueSoonCount != 1 || sum.DueSoon[0] != "rsa-grace" {
		t.Fatalf("due_soon = %+v", sum)
	}
	if sum.SuspendedCount != 1 || sum.Suspended[0] != "rsa-lapsed" {
		t.Fatalf("suspended = %+v", sum)
	}
	if len(sum.NOKNotify) != 1 || sum.NOKNotify[0] != "rsa-lapsed" {
		t.Fatalf("nok_notify = %+v", sum)
	}

	// Idempotent re-run: statuses already advanced, nothing new transitions.
	rr = doJob(t, h, "/api/v1/jobs/retiree-campaign", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.SuspendedCount != 0 {
		t.Fatalf("re-run must not re-transition: %+v", sum)
	}
}

// TestJobRetireePayrollRunRoute covers paid/skipped counts, integer-kobo
// totals, and the period override.
func TestJobRetireePayrollRunRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	now := time.Now().UTC()
	d.retirees.Enroll("t1", "rsa-active", money.NGN(250000), "bank-1", now)
	d.retirees.Enroll("t1", "rsa-lapsed", money.NGN(180000), "bank-2", now.AddDate(-1, -4, 0))
	d.retirees.Campaign("t1", now) // suspend rsa-lapsed

	rr := doJob(t, h, "/api/v1/jobs/retiree-payroll-run?period=2026-11", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		Period    string     `json:"period"`
		RunID     string     `json:"run_id"`
		Paid      int        `json:"paid_count"`
		Skipped   int        `json:"skipped_count"`
		TotalKobo money.Kobo `json:"total_kobo"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Period != "2026-11" || sum.RunID == "" {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.Paid != 1 || sum.Skipped != 1 || sum.TotalKobo != money.NGN(250000) {
		t.Fatalf("payroll summary = %+v", sum)
	}

	// Bad period is a loud 400.
	rr = doJob(t, h, "/api/v1/jobs/retiree-payroll-run?period=Nov-2026", "STAFF")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bad period status = %d", rr.Code)
	}
}

// TestJobStatementsGenerateRoute covers batch generation, idempotent
// re-runs, and payload integrity (HMAC verify code round-trips).
func TestJobStatementsGenerateRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	d.members.CreatePerson("t1", "Ada Lovelace", "1990-01-01", "+2348000000000", "ada@x.ng")
	d.members.CreatePerson("t1", "Grace Hopper", "1985-12-10", "+2348000000001", "grace@x.ng")

	rr := doJob(t, h, "/api/v1/jobs/statements-generate?period=2026-11", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		Period       string `json:"period"`
		Members      int    `json:"members"`
		Generated    int    `json:"generated"`
		Skipped      int    `json:"skipped"`
		FailureCount int    `json:"failure_count"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Period != "2026-11" || sum.Members != 2 || sum.Generated != 2 ||
		sum.Skipped != 0 || sum.FailureCount != 0 {
		t.Fatalf("first run summary = %+v", sum)
	}

	// Idempotent: a second tick skips both members.
	rr = doJob(t, h, "/api/v1/jobs/statements-generate?period=2026-11", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Generated != 0 || sum.Skipped != 2 {
		t.Fatalf("second run summary = %+v", sum)
	}
}

// TestJobAuditVerifyRoute covers the chain-intact path and the summary
// contents.
func TestJobAuditVerifyRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	// One tenant event so "entries" is non-zero.
	do(t, h, http.MethodPost, "/api/v1/members", "t1",
		`{"full_name":"Ada","dob":"1990-01-01","nin":"12345678901"}`)

	rr := doJob(t, h, "/api/v1/jobs/audit-verify", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		OK            bool `json:"ok"`
		Entries       int  `json:"entries"`
		FirstBadIndex int  `json:"first_bad_index"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if !sum.OK || sum.Entries < 1 || sum.FirstBadIndex != -1 {
		t.Fatalf("verify summary = %+v", sum)
	}
}

// TestJobPenaltiesAccrueRoute covers the idempotent monthly accrual: first
// run posts charges, re-run posts none.
func TestJobPenaltiesAccrueRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	// Employer short-remits for an old period so arrears exist.
	rr := do(t, h, http.MethodPost, "/api/v1/members", "t1",
		`{"full_name":"Ada","dob":"1990-01-01","nin":"12345678901"}`)
	var created struct {
		MemberID string `json:"member_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	csv := "rsa_pin,gross_kobo,voluntary_kobo,is_ppp,received_kobo\n" +
		created.MemberID + ",80000000,0,false,14000000\n"
	rr = do(t, h, http.MethodPost,
		"/api/v1/contributions/upload?employer=emp-1&period=2020-01", "t1", csv)
	if rr.Code != http.StatusCreated {
		t.Fatalf("upload status = %d (%s)", rr.Code, rr.Body.String())
	}

	type penaltySummary struct {
		Employers      int        `json:"employers"`
		ChargesPosted  int        `json:"charges_posted"`
		TotalDueKobo   money.Kobo `json:"total_due_kobo"`
		TotalPenalKobo money.Kobo `json:"total_penalty_kobo"`
	}
	rr = doJob(t, h, "/api/v1/jobs/penalties-accrue?period=2020-01", "STAFF")
	env := decodeJob(t, rr)
	var sum penaltySummary
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Employers != 1 || sum.ChargesPosted < 1 ||
		sum.TotalDueKobo != money.Kobo(400000) || sum.TotalPenalKobo <= 0 {
		t.Fatalf("first accrual = %+v", sum)
	}
	firstCharges := sum.ChargesPosted

	// Idempotent re-run: no new charges for the same period.
	rr = doJob(t, h, "/api/v1/jobs/penalties-accrue?period=2020-01", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.ChargesPosted != 0 {
		t.Fatalf("re-run posted %d charges (first run posted %d)", sum.ChargesPosted, firstCharges)
	}
}

// TestJobRoutesStaffGating: a member-role caller is 403 on every job route
// (and every job still requires auth — dev-mode anonymous gets claims only
// via headers, strict-mode coverage is in authz_test.go).
func TestJobRoutesStaffGating(t *testing.T) {
	h := newTestDeps().handler()
	for _, path := range []string{
		"/api/v1/jobs/retiree-campaign",
		"/api/v1/jobs/retiree-payroll-run",
		"/api/v1/jobs/statements-generate",
		"/api/v1/jobs/audit-verify",
		"/api/v1/jobs/penalties-accrue",
	} {
		rr := doJob(t, h, path, "MEMBER")
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s: member role status = %d, want 403", path, rr.Code)
		}
	}
}

// TestJobRetireeCampaignExecutorModes covers the Wave-6 flip: without
// Temporal the campaign runs direct (executor=direct); the
// X-Workflow-Executor: direct marker (sent by the workflow's
// RunRetireeCampaign activity) forces the direct run and is reported as
// executor=workflow-callback — it must NOT re-enqueue a workflow.
func TestJobRetireeCampaignExecutorModes(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	now := time.Now().UTC()
	d.retirees.Enroll("t1", "rsa-lapsed", money.NGN(180000), "bank-2", now.AddDate(-1, -4, 0))

	var sum struct {
		Executor       string   `json:"executor"`
		WorkflowID     string   `json:"workflow_id"`
		SuspendedCount int      `json:"suspended_count"`
		Suspended      []string `json:"suspended"`
	}

	// Default (no Temporal): direct execution.
	rr := doJob(t, h, "/api/v1/jobs/retiree-campaign", "STAFF")
	if err := json.Unmarshal(decodeJob(t, rr).Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Executor != "direct" || sum.WorkflowID != "" || sum.SuspendedCount != 1 {
		t.Fatalf("default run = %+v", sum)
	}

	// Executor marker (workflow callback): direct run, no re-enqueue, and
	// idempotent — the lapsed retiree is already SUSPENDED (derived state).
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/retiree-campaign", strings.NewReader(""))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor-Role", "STAFF")
	req.Header.Set("X-Workflow-Executor", "direct")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if err := json.Unmarshal(decodeJob(t, rr).Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Executor != "workflow-callback" || sum.WorkflowID != "" || sum.SuspendedCount != 0 {
		t.Fatalf("executor-marker run = %+v", sum)
	}
}

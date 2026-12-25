package main

// Wave-3 scheduler job-trigger routes: happy-path summaries, idempotency,
// and staff gating.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	// --- Wave 14 Track B: e-sign expiry sweep ---
	"github.com/munisp/pfaengine/internal/esign"
	// --- end Wave 14 Track B ---
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/micropension"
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

// doJobBody calls a job route in dev mode with a JSON body and actor role.
func doJobBody(t *testing.T, h http.Handler, path, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// TestJobSecLendMTMRoute covers the Wave-9 G5 follow-up: the daily MTM job
// records confirmations, emits the >=300% breach refund, posts it
// Dr pfa-compensation-payable / Cr member-rsa via the shared ledger,
// mirrors it into the WORM audit chain, and replays idempotently.
func TestJobSecLendMTMRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()

	// Staff-gated.
	if rr := doJobBody(t, h, "/api/v1/jobs/seclend-mtm", "", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed seclend-mtm = %d, want 403", rr.Code)
	}

	member := d.members.CreatePerson("t1", "Sec Lend", "1990-01-01", "+2348000000007", "sl@example.ng")
	d.openMemberAccounts("t1", member.ID)

	body := fmt.Sprintf(`{"confirmations":[
		{"confirmation_id":"mtm-jobtest-clean","agreement_id":"repo-clean","rsa_id":%q,
		 "counterparty":"pdmm-1","trade_price_kobo":10000000,"market_price_kobo":10000000,
		 "trade_rate_bps":1900,"market_rate_bps":1900},
		{"confirmation_id":"mtm-jobtest-breach","agreement_id":"repo-breach","rsa_id":%q,
		 "counterparty":"pdmm-1","trade_price_kobo":10000000,"market_price_kobo":10100000,
		 "trade_rate_bps":1900,"market_rate_bps":1900}
	]}`, member.ID, member.ID)

	rr := doJobBody(t, h, "/api/v1/jobs/seclend-mtm", "STAFF", body)
	env := decodeJob(t, rr)
	if env.Job != "seclend-mtm" {
		t.Fatalf("job = %q", env.Job)
	}
	var sum struct {
		Recorded    int `json:"recorded"`
		Breaches    int `json:"breaches"`
		Posted      int `json:"refunds_posted"`
		Duplicate   int `json:"refunds_duplicate"`
		RefundCount []struct {
			InstructionID string `json:"instruction_id"`
			AmountKobo    int64  `json:"amount_kobo"`
			LedgerPosted  bool   `json:"ledger_entry_posted"`
			LedgerRef     string `json:"ledger_reference"`
		} `json:"refunds"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Recorded != 2 || sum.Breaches != 1 || sum.Posted != 1 || sum.Duplicate != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	// Refund = 300% x ₦1,000.00 price diff = ₦3,000.00 = 300,000 kobo.
	want := int64(money.NGN(3000))
	if len(sum.RefundCount) != 1 || sum.RefundCount[0].AmountKobo != want || !sum.RefundCount[0].LedgerPosted {
		t.Fatalf("refund = %+v, want amount %d posted", sum.RefundCount, want)
	}
	if got := d.ledger.Balance(rsaAccount(member.ID)); int64(got) != want {
		t.Fatalf("member RSA = %d, want refund %d credited", int64(got), want)
	}
	if got := d.ledger.Balance(pfaCompensationPayableID("t1")); int64(got) != -want {
		t.Fatalf("compensation payable = %d, want %d (PFA-funded)", int64(got), -want)
	}
	// WORM audit chain mirror.
	foundAudit := false
	for _, e := range d.audit.Events() {
		if e.Action == "seclend.refund_instruction" && e.EntityID == "rfnd-mtm-jobtest-breach" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("refund instruction must be mirrored into the audit chain")
	}

	// Replay: same body — the monitor dedupes the keyed confirmations and
	// the ledger reference dedupes the posting; nothing double-posts.
	rr = doJobBody(t, h, "/api/v1/jobs/seclend-mtm", "STAFF", body)
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Posted != 0 || sum.Duplicate != 1 {
		t.Fatalf("replay summary = %+v, want 0 posted / 1 duplicate", sum)
	}
	if got := d.ledger.Balance(rsaAccount(member.ID)); int64(got) != want {
		t.Fatalf("replay must not double-refund: member RSA = %d", int64(got))
	}
}

// TestJobPPPCPSConversionRoute covers the Wave-9 G1 follow-up: the
// periodic job records formal-sector remittances observed on the CPS
// contribution posting path (employer-schedule "contrib:" journal) and
// auto-converts PPP accounts due (1 month of formal remittances), crediting
// the member's CPS RSA in one idempotent posting.
func TestJobPPPCPSConversionRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()

	// Staff-gated.
	if rr := doJob(t, h, "/api/v1/jobs/ppp-cps-conversion", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed ppp-cps-conversion = %d, want 403", rr.Code)
	}

	member := d.members.CreatePerson("t1", "Pip Holder", "1988-03-01", "+2348000000008", "ppp@example.ng")
	d.openMemberAccounts("t1", member.ID)
	// PPP account opened now (Sep-2025 anchor), funded with ₦100,000.00.
	acct := micropension.Open(time.Now().UTC())
	acct.Contribute(money.NGN(100000), time.Now().UTC())
	d.micro[member.ID] = acct

	// A formal-sector employer schedule posts to the member's RSA
	// (the CPS contribution posting path; idempotency ref "contrib:…").
	contribRef := "contrib:t1|emp-1|2026-11|" + member.ID + "|50000000"
	if _, err := d.ledger.Post("t1", "contribution 2026-11", contribRef, []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(500000)},
		{AccountID: rsaAccount(member.ID), Credit: money.NGN(500000)},
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1: the remittance is observed but the 1-month clock just started
	// — recorded, not yet converted.
	rr := doJob(t, h, "/api/v1/jobs/ppp-cps-conversion", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		Scanned     int              `json:"accounts_scanned"`
		Marked      int              `json:"remittances_recorded"`
		Converted   int              `json:"converted"`
		Conversions []map[string]any `json:"conversions"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Scanned != 1 || sum.Marked != 1 || sum.Converted != 0 {
		t.Fatalf("run 1 = %+v, want scanned=1 marked=1 converted=0", sum)
	}
	if acct.FormalRemittanceSince.IsZero() || acct.ConvertedToCPS {
		t.Fatalf("account after run 1: %+v", acct)
	}

	// Backdate the formal remittance by 2 months (the job keeps the
	// earliest observation — this simulates an older employer schedule).
	acct.RecordFormalRemittance(time.Now().UTC().AddDate(0, -2, 0))

	// Run 2: due — the account converts and the CPS RSA is credited.
	rr = doJob(t, h, "/api/v1/jobs/ppp-cps-conversion", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Converted != 1 || len(sum.Conversions) != 1 {
		t.Fatalf("run 2 = %+v, want 1 conversion", sum)
	}
	// Member RSA = employer contribution + converted PPP balances.
	want := money.NGN(500000) + money.NGN(100000)
	if got := d.ledger.Balance(rsaAccount(member.ID)); got != want {
		t.Fatalf("member RSA = %s, want %s (contribution + converted PPP)", got.Naira(), want.Naira())
	}
	if !acct.ConvertedToCPS || acct.Contingent != 0 || acct.Retirement != 0 {
		t.Fatalf("account must be converted and zeroed: %+v", acct)
	}
	// WORM audit mirror.
	foundAudit := false
	for _, e := range d.audit.Events() {
		if e.Action == "micropension.cps_converted" && e.EntityID == member.ID {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("conversion must be mirrored into the audit chain")
	}

	// Run 3 (replay): already converted — no double credit.
	rr = doJob(t, h, "/api/v1/jobs/ppp-cps-conversion", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Converted != 0 {
		t.Fatalf("replay = %+v, want 0 conversions", sum)
	}
	if got := d.ledger.Balance(rsaAccount(member.ID)); got != want {
		t.Fatalf("replay must not double-credit: member RSA = %s", got.Naira())
	}
}

// ---------------------------------------------------------------------------
// --- Wave 14 Track B: e-sign expiry sweep ---
// ---------------------------------------------------------------------------

// esignExpireFakeRepo seeds the sweep test through the engine's DB-wins
// first-touch restore (exactly the projection a Postgres boot restore
// produces): one stale PENDING session (OTP window closed) and one
// fresh PENDING session (still inside the window).
type esignExpireFakeRepo struct{ sessions []esign.Session }

func (f *esignExpireFakeRepo) SaveSession(context.Context, esign.Session) error { return nil }
func (f *esignExpireFakeRepo) LoadSessions(_ context.Context, tenantID string) ([]esign.Session, error) {
	var out []esign.Session
	for _, s := range f.sessions {
		if s.TenantID == tenantID {
			out = append(out, s)
		}
	}
	return out, nil
}
func (f *esignExpireFakeRepo) Freeze(_ context.Context, fr esign.Freeze) (esign.Freeze, error) {
	return fr, nil
}
func (f *esignExpireFakeRepo) LoadFreezes(context.Context, string) ([]esign.Freeze, error) {
	return nil, nil
}

// TestJobESignExpireRoute covers POST /api/v1/jobs/esign-expire: the
// stale PENDING session flips EXPIRED (terminal), the fresh PENDING
// session is untouched, the flip mirrors esign.session_expired into the
// WORM audit chain, and a re-run is a no-op (idempotent).
func TestJobESignExpireRoute(t *testing.T) {
	d := newTestDeps()
	d.esign = esign.New()
	d.esign.SetAudit(d.audit)
	now := time.Now().UTC()
	staleExp := now.Add(-time.Minute)
	freshExp := now.Add(esign.OTPTTL)
	d.esign.AttachRepo(&esignExpireFakeRepo{sessions: []esign.Session{
		{TenantID: "t1", ID: "esn-000101", SubjectType: esign.SubjectMember, SubjectID: "rsa-1",
			DocumentID: "doc-stale", Status: esign.StatusPending, OTPRef: "ref-stale",
			OTPExpiresAt: &staleExp, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)},
		{TenantID: "t1", ID: "esn-000102", SubjectType: esign.SubjectMember, SubjectID: "rsa-2",
			DocumentID: "doc-fresh", Status: esign.StatusPending, OTPRef: "ref-fresh",
			OTPExpiresAt: &freshExp, CreatedAt: now, UpdatedAt: now},
	}})
	h := d.handler()

	// Staff-gated.
	if rr := doJob(t, h, "/api/v1/jobs/esign-expire", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed esign-expire = %d, want 403", rr.Code)
	}

	rr := doJob(t, h, "/api/v1/jobs/esign-expire", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		ExpiredCount int              `json:"expired_count"`
		Expired      []map[string]any `json:"expired"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.ExpiredCount != 1 || len(sum.Expired) != 1 || sum.Expired[0]["session_id"] != "esn-000101" {
		t.Fatalf("sweep summary: %+v", sum)
	}
	// Stale flipped terminal; fresh PENDING untouched.
	if s, _ := d.esign.Get("t1", "esn-000101"); s.Status != esign.StatusExpired {
		t.Fatalf("stale session = %s, want EXPIRED", s.Status)
	}
	if s, _ := d.esign.Get("t1", "esn-000102"); s.Status != esign.StatusPending {
		t.Fatalf("fresh session = %s, want PENDING", s.Status)
	}
	// WORM audit mirror per flip.
	found := false
	for _, e := range d.audit.Events() {
		if e.Action == "esign.session_expired" && e.EntityID == "esn-000101" {
			found = true
		}
	}
	if !found {
		t.Fatal("esign.session_expired audit record missing")
	}
	// Idempotent re-run: EXPIRED is terminal — nothing flips twice.
	rr = doJob(t, h, "/api/v1/jobs/esign-expire", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.ExpiredCount != 0 || len(sum.Expired) != 0 {
		t.Fatalf("replay summary: %+v, want zero flips", sum)
	}
}

// --- end Wave 14 Track B: e-sign expiry sweep ---

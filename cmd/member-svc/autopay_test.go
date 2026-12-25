package main

// Wave 13 (Track D): autopay self-service routes + the two scheduler jobs
// (daily standing micro-debit run, weekly unfunded-PPP activation sweep).
// The rail seam is stubbed (no network); unique tenants keep tests robust
// against the process-wide autopay engine singleton and shared-DB runs.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/autopay"
	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/vendors"
)

// autopayTenant returns a per-test tenant id.
func autopayTenant(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// autopayPlanBody is the plan payload returned by the plan routes.
type autopayPlanBody struct {
	Plan autopay.Plan `json:"plan"`
}

func decodeAutopayPlan(t *testing.T, raw []byte) autopay.Plan {
	t.Helper()
	var out autopayPlanBody
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Plan
}

func TestAutopayPlanRoutes(t *testing.T) {
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Auto Payer","dob":"1991-06-01","nin":"12345678911","phone":"+2348000000011"}`)
	self := map[string]string{"X-Actor": memberID}

	// Self-service create: weekly ₦500 plan on Monday (weekday 1).
	rr := doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/autopay-plans", "t1",
		`{"amount_kobo":50000,"frequency":"WEEKLY","weekday":1,"rail":"paystack","rail_ref":"tok-1"}`, self)
	if rr.Code != 201 {
		t.Fatalf("create status = %d (%s)", rr.Code, rr.Body.String())
	}
	plan := decodeAutopayPlan(t, rr.Body.Bytes())
	if plan.ID == "" || plan.Status != autopay.Active || plan.AmountKobo != money.NGN(500) ||
		plan.Frequency != autopay.Weekly || plan.Weekday == nil || *plan.Weekday != 1 || plan.RailRef != "tok-1" {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.NextRunOn.Weekday() != time.Monday || !plan.NextRunOn.After(time.Now().UTC()) {
		t.Fatalf("next_run_on must be a future Monday: %v", plan.NextRunOn)
	}

	// Validation: below the ₦100 floor, bad frequency fields, unknown rail.
	for body, want := range map[string]int{
		`{"amount_kobo":5000,"frequency":"DAILY","rail":"paystack"}`:                  422,
		`{"amount_kobo":10000,"frequency":"YEARLY","rail":"paystack"}`:                422,
		`{"amount_kobo":10000,"frequency":"WEEKLY","rail":"paystack"}`:                422,
		`{"amount_kobo":10000,"frequency":"MONTHLY","monthday":32,"rail":"paystack"}`: 422,
		`{"amount_kobo":10000,"frequency":"DAILY","rail":"wise"}`:                     400,
	} {
		if rr := doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/autopay-plans", "t1", body, self); rr.Code != want {
			t.Fatalf("body %s: status = %d, want %d (%s)", body, rr.Code, want, rr.Body.String())
		}
	}

	// Another member may not manage the plan.
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/autopay-plans", "t1",
		`{"amount_kobo":10000,"frequency":"DAILY","rail":"paystack"}`,
		map[string]string{"X-Actor": "mallory"}); rr.Code != 403 {
		t.Fatalf("other-member create = %d, want 403", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/members/"+memberID+"/autopay-plans", "t1", "",
		map[string]string{"X-Actor": "mallory"}); rr.Code != 403 {
		t.Fatalf("other-member list = %d, want 403", rr.Code)
	}

	// Staff create + list.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/autopay-plans", "t1",
		`{"amount_kobo":10000,"frequency":"DAILY","rail":"nip"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("staff create = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodGet, "/api/v1/members/"+memberID+"/autopay-plans", "t1", "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("list = %d", rr.Code)
	}
	var list struct {
		Plans []autopay.Plan `json:"plans"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Plans) != 2 {
		t.Fatalf("plans = %+v", list.Plans)
	}

	// Pause → resume → cancel lifecycle (member self-service).
	pause := func(action string, hdr map[string]string) *httptest.ResponseRecorder {
		return doHdr(t, h, http.MethodPost, "/api/v1/autopay-plans/"+plan.ID+"/"+action, "t1", "", hdr)
	}
	if rr := pause("pause", self); rr.Code != 200 || decodeAutopayPlan(t, rr.Body.Bytes()).Status != autopay.Paused {
		t.Fatalf("pause = %d (%s)", rr.Code, rr.Body.String())
	}
	if rr := pause("resume", self); rr.Code != 200 || decodeAutopayPlan(t, rr.Body.Bytes()).Status != autopay.Active {
		t.Fatalf("resume = %d (%s)", rr.Code, rr.Body.String())
	}
	if rr := pause("cancel", self); rr.Code != 200 || decodeAutopayPlan(t, rr.Body.Bytes()).Status != autopay.Cancelled {
		t.Fatalf("cancel = %d (%s)", rr.Code, rr.Body.String())
	}
	if rr := pause("pause", staffHdr); rr.Code != 409 {
		t.Fatalf("pause cancelled = %d, want 409", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/autopay-plans/ap-404/pause", "t1", "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown plan = %d, want 404", rr.Code)
	}
}

// seedAutopayMember registers a member directly on the deps registry
// (job tests need members under their unique tenant).
func seedAutopayMember(d *deps, tenant, name, phone string) string {
	p := d.members.CreatePerson(tenant, name, "1990-01-01", phone, "")
	return p.ID
}

// makePlanDue back-dates a plan's schedule so the daily job finds it due
// today (AdvanceNextRun from a past asOf yields a past next_run_on — the
// engine's documented "missed days skip" path).
func makePlanDue(t *testing.T, eng *autopay.Engine, tenant string, p autopay.Plan) autopay.Plan {
	t.Helper()
	upd, err := eng.AdvanceNextRun(tenant, p.ID, time.Now().UTC().AddDate(0, 0, -10))
	if err != nil {
		t.Fatal(err)
	}
	if upd.NextRunOn.After(time.Now().UTC()) {
		t.Fatalf("plan not due after back-date: %v", upd.NextRunOn)
	}
	return upd
}

type autopayJobSummary struct {
	PlansDue   int `json:"plans_due"`
	Initiated  int `json:"initiated"`
	FailedRail int `json:"failed_rail"`
	Failed     int `json:"failed"`
	AutoPaused int `json:"auto_paused"`
	Skipped    int `json:"skipped"`
	Reconciled int `json:"reconciled"`
}

func runAutopayJob(t *testing.T, h http.Handler, tenant string) autopayJobSummary {
	t.Helper()
	rr := doRole(t, h, http.MethodPost, "/api/v1/jobs/autopay-run", tenant, "STAFF", "")
	env := decodeJob(t, rr)
	if env.Job != "autopay-run" {
		t.Fatalf("job = %q", env.Job)
	}
	var sum autopayJobSummary
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

func TestJobAutopayRunInitiation(t *testing.T) {
	rail := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	stubRails(t, map[string]vendors.Rail{"paystack": rail})
	d := newTestDeps()
	h := d.handler()
	tenant := autopayTenant("ap-job")
	eng := autopayEngine()
	memberID := seedAutopayMember(d, tenant, "Due Daily", "+2348000000021")

	p, err := eng.CreatePlan(tenant, autopay.CreatePlanInput{
		MemberID: memberID, AmountKobo: money.NGN(150), Frequency: autopay.Daily, Rail: "paystack",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	due := makePlanDue(t, eng, tenant, p)
	runOn := due.NextRunOn

	// First run: the due plan initiates one instant top-up.
	sum := runAutopayJob(t, h, tenant)
	if sum.PlansDue != 1 || sum.Initiated != 1 || sum.FailedRail != 0 || sum.Skipped != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if rail.calls != 1 {
		t.Fatalf("rail calls = %d, want 1 (idempotent)", rail.calls)
	}
	ref := autopay.RunRef(p.ID, runOn)
	run, ok := eng.Run(tenant, p.ID, runOn)
	if !ok || run.Status != autopay.RunInitiated || run.InstantRef != ref {
		t.Fatalf("run = %+v, %v", run, ok)
	}
	tp, ok := instantTopups.ByReference(ref)
	if !ok || tp.Status != contribution.InstantPending || tp.Amount != money.NGN(150) || tp.MemberID != memberID {
		t.Fatalf("instant top-up not anchored: %+v, %v", tp, ok)
	}
	// The schedule advanced past today (missed days skipped, not caught up).
	if after, _ := eng.Plan(tenant, p.ID); !after.NextRunOn.After(time.Now().UTC().Truncate(24 * time.Hour)) {
		t.Fatalf("schedule did not advance: %v", after.NextRunOn)
	}

	// Idempotent re-run: nothing due anymore, no second rail call.
	sum = runAutopayJob(t, h, tenant)
	if sum.PlansDue != 0 || sum.Initiated != 0 || sum.Skipped != 0 {
		t.Fatalf("replay summary = %+v", sum)
	}
	if rail.calls != 1 {
		t.Fatalf("replay re-called the rail: %d", rail.calls)
	}
}

func TestJobAutopayRunRailUnconfigured(t *testing.T) {
	stubRails(t, map[string]vendors.Rail{}) // fail-closed: no rails configured
	d := newTestDeps()
	h := d.handler()
	tenant := autopayTenant("ap-norail")
	eng := autopayEngine()
	memberID := seedAutopayMember(d, tenant, "No Rail", "+2348000000022")

	p, err := eng.CreatePlan(tenant, autopay.CreatePlanInput{
		MemberID: memberID, AmountKobo: money.NGN(200), Frequency: autopay.Daily, Rail: "paystack",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	due := makePlanDue(t, eng, tenant, p)

	sum := runAutopayJob(t, h, tenant)
	if sum.PlansDue != 1 || sum.Initiated != 0 || sum.FailedRail != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	run, ok := eng.Run(tenant, p.ID, due.NextRunOn)
	if !ok || run.Status != autopay.RunFailed ||
		!strings.HasPrefix(run.FailureReason, "RAIL_UNCONFIGURED") {
		t.Fatalf("run = %+v, %v", run, ok)
	}
	// Documented policy: RAIL_UNCONFIGURED does NOT count toward auto-pause.
	plan, _ := eng.Plan(tenant, p.ID)
	if plan.FailCount != 0 || plan.Status != autopay.Active {
		t.Fatalf("unconfigured rail must not move fail_count: %+v", plan)
	}
}

func TestJobAutopayRunReconcile(t *testing.T) {
	rail := &fakeRail{name: "opay", resp: vendors.RailResponse{USSDCode: "*737*50*1#"}}
	stubRails(t, map[string]vendors.Rail{"opay": rail})
	d := newTestDeps()
	h := d.handler()
	tenant := autopayTenant("ap-recon")
	eng := autopayEngine()
	memberID := seedAutopayMember(d, tenant, "Recon Ciled", "+2348000000023")

	p, err := eng.CreatePlan(tenant, autopay.CreatePlanInput{
		MemberID: memberID, AmountKobo: money.NGN(250), Frequency: autopay.Daily, Rail: "opay",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	due := makePlanDue(t, eng, tenant, p)
	runOn := due.NextRunOn
	if sum := runAutopayJob(t, h, tenant); sum.Initiated != 1 {
		t.Fatalf("initiation = %+v", sum)
	}
	ref := autopay.RunRef(p.ID, runOn)
	now := time.Now().UTC()

	// The Wave-10 webhook path settles the top-up CONFIRMED; the next job
	// tick reconciles the run SETTLED.
	if _, res := instantTopups.Settle("evt-ap-1", ref, money.NGN(250), contribution.InstantConfirmed, "", now); res != contribution.ConfirmApplied {
		t.Fatalf("settle = %v", res)
	}
	sum := runAutopayJob(t, h, tenant)
	if sum.Reconciled != 1 {
		t.Fatalf("reconcile summary = %+v", sum)
	}
	run, _ := eng.Run(tenant, p.ID, runOn)
	if run.Status != autopay.RunSettled {
		t.Fatalf("run after reconcile = %+v", run)
	}
	plan, _ := eng.Plan(tenant, p.ID)
	if plan.LastRunAt == nil || plan.FailCount != 0 {
		t.Fatalf("plan after settle = %+v", plan)
	}

	// Failure path: a second run settled FAILED counts toward auto-pause.
	runOn2 := runOn.AddDate(0, 0, 1)
	if _, _, err := eng.RecordRun(tenant, p.ID, runOn2, p.AmountKobo); err != nil {
		t.Fatal(err)
	}
	ref2 := autopay.RunRef(p.ID, runOn2)
	instantTopups.Put(contribution.InstantTopup{
		Reference: ref2, TenantID: tenant, MemberID: memberID, Rail: "opay",
		Amount: p.AmountKobo, Status: contribution.InstantPending, InitiatedAt: now,
	}, ref2)
	if _, res := instantTopups.Settle("evt-ap-2", ref2, p.AmountKobo, contribution.InstantFailed, "insufficient funds", now); res != contribution.ConfirmApplied {
		t.Fatalf("settle2 = %v", res)
	}
	sum = runAutopayJob(t, h, tenant)
	if sum.Reconciled != 1 {
		t.Fatalf("failure reconcile summary = %+v", sum)
	}
	run2, _ := eng.Run(tenant, p.ID, runOn2)
	if run2.Status != autopay.RunFailed || run2.FailureReason != "insufficient funds" {
		t.Fatalf("failed run = %+v", run2)
	}
	plan, _ = eng.Plan(tenant, p.ID)
	if plan.FailCount != 1 || plan.Status != autopay.Active {
		t.Fatalf("plan after one failure = %+v", plan)
	}
}

func TestJobPPPActivationSweep(t *testing.T) {
	d := newTestDeps()
	sender := &notify.MockSender{}
	d.notify = notify.NewService(sender)
	h := d.handler()
	tenant := autopayTenant("ap-sweep")
	now := time.Now().UTC()

	// m1: unfunded PPP account opened 40 days ago → eligible.
	m1 := seedAutopayMember(d, tenant, "Dormant Dee", "+2348000000031")
	d.micro[m1] = micropension.Open(now.AddDate(0, 0, -40))
	// m2: funded (one contribution) → skipped.
	m2 := seedAutopayMember(d, tenant, "Funded Fred", "+2348000000032")
	a2 := micropension.Open(now.AddDate(0, 0, -60))
	a2.Contribute(money.NGN(100), now.AddDate(0, 0, -30))
	d.micro[m2] = a2
	// m3: unfunded but opened 5 days ago → too recent.
	m3 := seedAutopayMember(d, tenant, "New Ngozi", "+2348000000033")
	d.micro[m3] = micropension.Open(now.AddDate(0, 0, -5))
	// m4: no PPP account → not scanned.
	seedAutopayMember(d, tenant, "Plain Paul", "+2348000000034")
	// m5: CPS-converted → excluded.
	m5 := seedAutopayMember(d, tenant, "Converted Kweku", "+2348000000035")
	a5 := micropension.Open(now.AddDate(0, 0, -90))
	a5.ConvertedToCPS = true
	d.micro[m5] = a5

	run := func() (sum struct {
		Scanned    int `json:"accounts_scanned"`
		Eligible   int `json:"eligible"`
		Nudged     int `json:"nudged"`
		Duplicates int `json:"skipped_duplicate"`
		Failed     int `json:"notify_failed"`
		Days       int `json:"inactive_days"`
	}) {
		rr := doRole(t, h, http.MethodPost, "/api/v1/jobs/ppp-activation-sweep", tenant, "STAFF", "")
		env := decodeJob(t, rr)
		if env.Job != "ppp-activation-sweep" {
			t.Fatalf("job = %q", env.Job)
		}
		if err := json.Unmarshal(env.Summary, &sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}

	sum := run()
	if sum.Scanned != 3 || sum.Eligible != 1 || sum.Nudged != 1 || sum.Duplicates != 0 || sum.Failed != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.Days != 30 {
		t.Fatalf("inactive_days default = %d, want 30", sum.Days)
	}
	if len(sender.Delivered) != 1 || !strings.Contains(sender.Delivered[0], "Dormant Dee") ||
		!strings.Contains(sender.Delivered[0], "+2348000000031") {
		t.Fatalf("deliveries = %+v", sender.Delivered)
	}
	// WORM audit per nudge, keyed member|ISO-week (the dedupe anchor).
	foundAudit := false
	for _, e := range d.audit.Events() {
		if e.TenantID == tenant && e.Action == "ppp.activation_nudge" &&
			strings.HasPrefix(e.EntityID, m1+"|") {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("no ppp.activation_nudge WORM audit record")
	}

	// Idempotent per account + ISO week: the same-week re-run is a
	// duplicate, never a second nudge.
	sum = run()
	if sum.Eligible != 1 || sum.Nudged != 0 || sum.Duplicates != 1 {
		t.Fatalf("replay summary = %+v", sum)
	}
	if len(sender.Delivered) != 1 {
		t.Fatalf("re-nudge delivered: %+v", sender.Delivered)
	}

	// Staff gating: members may not trigger the sweep.
	if rr := doRole(t, h, http.MethodPost, "/api/v1/jobs/ppp-activation-sweep", tenant, "", ""); rr.Code != 403 {
		t.Fatalf("non-staff sweep = %d, want 403", rr.Code)
	}
}

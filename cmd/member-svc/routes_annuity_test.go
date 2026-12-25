package main

// Wave 13 (Track F): annuity marketplace quote register + comparison
// routes, withdrawal-schedule self-service routes, and the daily
// programmed-withdrawal autopay payout job. Unique tenants keep tests
// robust against the process-wide annuity engine singleton and shared-DB
// runs.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/annuity"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// annuityTenant returns a per-test tenant id.
func annuityTenant(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// annuityQuoteBody is the quote payload returned by the quote routes.
type annuityQuoteBody struct {
	Quote annuity.AnnuityQuote `json:"quote"`
}

func decodeAnnuityQuote(t *testing.T, raw []byte) annuity.AnnuityQuote {
	t.Helper()
	var out annuityQuoteBody
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Quote
}

func annuityQuotePayload(name, licence string, minAge, maxAge int, sex string, income money.Kobo) string {
	return fmt.Sprintf(`{"insurer_name":%q,"insurer_licence":%q,"product_name":"RetireSure",`+
		`"min_age":%d,"max_age":%d,"sex":%q,"guarantee_years":10,`+
		`"monthly_income_per_million_kobo":%d,"effective_from":"2026-01-01"}`,
		name, licence, minAge, maxAge, sex, int64(income))
}

func TestAnnuityQuoteRoutes(t *testing.T) {
	h := newTestDeps().handler()
	tenant := annuityTenant("ann-quote")

	// Staff register two quotes.
	for _, body := range []string{
		annuityQuotePayload("AXA Mansard", "NAICOM-033", 50, 70, "ANY", 620_000),
		annuityQuotePayload("Leadway", "NAICOM-017", 50, 70, "M", 590_000),
	} {
		if rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes", tenant, body, staffHdr); rr.Code != 201 {
			t.Fatalf("create status = %d (%s)", rr.Code, rr.Body.String())
		}
	}

	// Validation: bad age band, bad sex, missing licence, non-positive
	// income, inverted effective window.
	for body, want := range map[string]int{
		annuityQuotePayload("X", "L-1", 70, 50, "ANY", 100):   422,
		annuityQuotePayload("X", "L-1", 50, 70, "OTHER", 100): 422,
		annuityQuotePayload("X", "", 50, 70, "ANY", 100):      422,
		annuityQuotePayload("X", "L-1", 50, 70, "ANY", 0):     422,
		`{"insurer_name":"X","insurer_licence":"L","product_name":"P","min_age":50,"max_age":70,"sex":"ANY","monthly_income_per_million_kobo":100,"effective_from":"2026-02-01","effective_to":"2026-01-01"}`: 422,
	} {
		if rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes", tenant, body, staffHdr); rr.Code != want {
			t.Fatalf("body %s: status = %d, want %d (%s)", body, rr.Code, want, rr.Body.String())
		}
	}

	// Members may not maintain the register.
	memberHdr := map[string]string{"X-Actor": "some-member"}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes", tenant,
		annuityQuotePayload("Y", "L-2", 50, 70, "ANY", 100), memberHdr); rr.Code != 403 {
		t.Fatalf("member create = %d, want 403", rr.Code)
	}

	// Staff list: both quotes, ACTIVE.
	rr := doHdr(t, h, http.MethodGet, "/api/v1/annuity/quotes", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("list = %d", rr.Code)
	}
	var list struct {
		Quotes []annuity.AnnuityQuote `json:"quotes"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Quotes) != 2 {
		t.Fatalf("quotes = %+v", list.Quotes)
	}

	// Withdraw (idempotent, terminal) + unknown id 404.
	id := list.Quotes[0].ID
	rr = doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes/"+id+"/withdraw", tenant, "", staffHdr)
	if rr.Code != 200 || decodeAnnuityQuote(t, rr.Body.Bytes()).Status != annuity.QuoteWithdrawn {
		t.Fatalf("withdraw = %d (%s)", rr.Code, rr.Body.String())
	}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes/"+id+"/withdraw", tenant, "", staffHdr); rr.Code != 200 {
		t.Fatalf("re-withdraw = %d, want 200 (idempotent)", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes/aq-404/withdraw", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown withdraw = %d, want 404", rr.Code)
	}
}

func TestAnnuityComparisonRoute(t *testing.T) {
	h := newTestDeps().handler()
	tenant := annuityTenant("ann-cmp")
	memberID := onboardMemberC(t, h,
		`{"full_name":"Retiring Rose","dob":"1966-03-01","nin":"12345678912","phone":"+2348000000041"}`)
	self := map[string]string{"X-Actor": memberID}

	// Three quotes: best ANY-sex, worse M-sex, and a WITHDRAWN one that
	// must never rank (plus a F quote that must not match an M member).
	mk := func(body string) string {
		rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes", tenant, body, staffHdr)
		if rr.Code != 201 {
			t.Fatalf("seed quote = %d (%s)", rr.Code, rr.Body.String())
		}
		return decodeAnnuityQuote(t, rr.Body.Bytes()).ID
	}
	bestID := mk(annuityQuotePayload("AXA Mansard", "NAICOM-033", 50, 70, "ANY", 620_000))
	mk(annuityQuotePayload("Leadway", "NAICOM-017", 50, 70, "M", 590_000))
	worseF := mk(annuityQuotePayload("AIICO", "NAICOM-009", 50, 70, "F", 700_000))
	withdrawnID := mk(annuityQuotePayload("Cornerstone", "NAICOM-021", 50, 70, "ANY", 800_000))
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/annuity/quotes/"+withdrawnID+"/withdraw", tenant, "", staffHdr); rr.Code != 200 {
		t.Fatalf("withdraw = %d", rr.Code)
	}

	rr := doHdr(t, h, http.MethodGet,
		"/api/v1/members/"+memberID+"/annuity-comparison?purchase_kobo=100000000&age=60&sex=M", tenant, "", self)
	if rr.Code != 200 {
		t.Fatalf("compare = %d (%s)", rr.Code, rr.Body.String())
	}
	var body struct {
		Comparison annuity.Comparison `json:"comparison"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	cmp := body.Comparison
	if !cmp.IllustrativeOnly || cmp.Disclaimer == "" {
		t.Fatalf("disclaimer flag/copy missing: %+v", cmp)
	}
	// ₦100,000,000 kobo purchase = 100 × ₦1m units: 620,000 × 100.
	if len(cmp.Quotes) != 2 {
		t.Fatalf("ranked quotes = %+v", cmp.Quotes)
	}
	if cmp.Quotes[0].Quote.ID != bestID || cmp.Quotes[0].Rank != 1 ||
		cmp.Quotes[0].MonthlyIncome != money.Kobo(62_000_000) ||
		cmp.Quotes[0].SpreadVsBest != 0 {
		t.Fatalf("best row = %+v", cmp.Quotes[0])
	}
	if cmp.Quotes[1].MonthlyIncome != money.Kobo(59_000_000) ||
		cmp.Quotes[1].SpreadVsBest != money.Kobo(3_000_000) {
		t.Fatalf("second row = %+v", cmp.Quotes[1])
	}
	if cmp.BestMonthlyIncome != money.Kobo(62_000_000) ||
		cmp.WorstMonthlyIncome != money.Kobo(59_000_000) ||
		cmp.Spread != money.Kobo(3_000_000) {
		t.Fatalf("summary = %+v", cmp)
	}
	for _, q := range cmp.Quotes {
		if q.Quote.ID == worseF || q.Quote.ID == withdrawnID {
			t.Fatalf("filtered quote ranked: %+v", q)
		}
	}

	// Female member: the F-only quote (700,000) wins over ANY (620,000).
	rr = doHdr(t, h, http.MethodGet,
		"/api/v1/members/"+memberID+"/annuity-comparison?purchase_kobo=1000000&age=60&sex=F", tenant, "", self)
	if rr.Code != 200 {
		t.Fatalf("compare F = %d", rr.Code)
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if got := body.Comparison.Quotes; len(got) != 2 || got[0].Quote.ID != worseF {
		t.Fatalf("F ranking = %+v", got)
	}

	// Bad params, other-member 403, unknown member 404.
	if rr := doHdr(t, h, http.MethodGet,
		"/api/v1/members/"+memberID+"/annuity-comparison?purchase_kobo=abc&age=60&sex=M", tenant, "", self); rr.Code != 400 {
		t.Fatalf("bad purchase = %d, want 400", rr.Code)
	}
	for _, qs := range []string{
		"purchase_kobo=0&age=60&sex=M",
		"purchase_kobo=1000000&age=0&sex=M",
		"purchase_kobo=1000000&age=60&sex=OTHER",
	} {
		if rr := doHdr(t, h, http.MethodGet,
			"/api/v1/members/"+memberID+"/annuity-comparison?"+qs, tenant, "", self); rr.Code != 422 {
			t.Fatalf("query %s: status = %d, want 422", qs, rr.Code)
		}
	}
	if rr := doHdr(t, h, http.MethodGet,
		"/api/v1/members/"+memberID+"/annuity-comparison?purchase_kobo=1000000&age=60&sex=M", tenant, "",
		map[string]string{"X-Actor": "mallory"}); rr.Code != 403 {
		t.Fatalf("other-member compare = %d, want 403", rr.Code)
	}
	if rr := doHdr(t, h, http.MethodGet,
		"/api/v1/members/m-404/annuity-comparison?purchase_kobo=1000000&age=60&sex=M", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown member compare = %d, want 404", rr.Code)
	}
}

func TestWithdrawalScheduleRoutes(t *testing.T) {
	h := newTestDeps().handler()
	tenant := annuityTenant("ann-sched")
	memberID := onboardMemberC(t, h,
		`{"full_name":"Scheduler Sam","dob":"1958-09-12","nin":"12345678913","phone":"+2348000000042"}`)
	self := map[string]string{"X-Actor": memberID}

	// Self-service create: FIXED ₦50,000 on the 15th.
	rr := doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/withdrawal-schedules", tenant,
		`{"kind":"FIXED_AMOUNT","amount_kobo":5000000,"monthday":15,"bank_ref":"0123456789-GTB"}`, self)
	if rr.Code != 201 {
		t.Fatalf("create = %d (%s)", rr.Code, rr.Body.String())
	}
	var created struct {
		Schedule annuity.Schedule `json:"schedule"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	s := created.Schedule
	if s.ID == "" || s.Status != annuity.ScheduleActive || s.Kind != annuity.FixedAmount ||
		s.AmountKobo == nil || *s.AmountKobo != money.Kobo(5_000_000) || s.Monthday != 15 {
		t.Fatalf("schedule = %+v", s)
	}
	if !s.NextRunOn.After(time.Now().UTC().Add(-24 * time.Hour)) {
		t.Fatalf("next_run_on not in the future: %v", s.NextRunOn)
	}

	// Validation matrix: kind fields, monthday bounds, bank ref.
	for body, want := range map[string]int{
		`{"kind":"FIXED_AMOUNT","monthday":15,"bank_ref":"r"}`:                  422,
		`{"kind":"PCT_BALANCE","amount_kobo":100,"monthday":15,"bank_ref":"r"}`: 422,
		`{"kind":"PCT_BALANCE","pct_mille":1001,"monthday":15,"bank_ref":"r"}`:  422,
		`{"kind":"PCT_BALANCE","pct_mille":5,"monthday":29,"bank_ref":"r"}`:     422,
		`{"kind":"PCT_BALANCE","pct_mille":5,"monthday":0,"bank_ref":"r"}`:      422,
		`{"kind":"PCT_BALANCE","pct_mille":5,"monthday":15}`:                    422,
		`{"kind":"YEARLY","amount_kobo":100,"monthday":15,"bank_ref":"r"}`:      422,
	} {
		if rr := doHdr(t, h, http.MethodPost, "/api/v1/members/"+memberID+"/withdrawal-schedules", tenant, body, self); rr.Code != want {
			t.Fatalf("body %s: status = %d, want %d (%s)", body, rr.Code, want, rr.Body.String())
		}
	}

	// Another member may not manage the schedule.
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/members/"+memberID+"/withdrawal-schedules", tenant, "",
		map[string]string{"X-Actor": "mallory"}); rr.Code != 403 {
		t.Fatalf("other-member list = %d, want 403", rr.Code)
	}

	// Staff list: one schedule.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/members/"+memberID+"/withdrawal-schedules", tenant, "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("list = %d", rr.Code)
	}
	var list struct {
		Schedules []annuity.Schedule `json:"schedules"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Schedules) != 1 {
		t.Fatalf("schedules = %+v", list.Schedules)
	}

	// Pause → resume → cancel lifecycle (member self-service).
	act := func(action string, hdr map[string]string) *struct{ Code int } {
		rr := doHdr(t, h, http.MethodPost, "/api/v1/withdrawal-schedules/"+s.ID+"/"+action, tenant, "", hdr)
		return &struct{ Code int }{rr.Code}
	}
	if a := act("pause", self); a.Code != 200 {
		t.Fatalf("pause = %d", a.Code)
	}
	if a := act("resume", self); a.Code != 200 {
		t.Fatalf("resume = %d", a.Code)
	}
	if a := act("cancel", self); a.Code != 200 {
		t.Fatalf("cancel = %d", a.Code)
	}
	// CANCELLED is terminal: pause is 409; unknown schedule is 404.
	if a := act("pause", staffHdr); a.Code != 409 {
		t.Fatalf("pause cancelled = %d, want 409", a.Code)
	}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/withdrawal-schedules/ws-404/pause", tenant, "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown schedule = %d, want 404", rr.Code)
	}
}

type autopayCalJobSummary struct {
	SchedulesDue   int `json:"schedules_due"`
	Paid           int `json:"paid"`
	Failed         int `json:"failed"`
	FailedPlatform int `json:"failed_platform"`
	AutoPaused     int `json:"auto_paused"`
	Skipped        int `json:"skipped"`
}

func runAutopayCalJob(t *testing.T, h http.Handler, tenant string) autopayCalJobSummary {
	t.Helper()
	rr := doRole(t, h, http.MethodPost, "/api/v1/jobs/autopay-calendar-run", tenant, "STAFF", "")
	env := decodeJob(t, rr)
	if env.Job != "autopay-calendar-run" {
		t.Fatalf("job = %q", env.Job)
	}
	var sum autopayCalJobSummary
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

// fundRSA opens the custody + RSA accounts and posts a funding entry
// (Dr custody-cash / Cr member-rsa) — the same direction contributions
// post on the Wave-2 money path.
func fundRSA(t *testing.T, d *deps, tenant, memberID string, amount money.Kobo) {
	t.Helper()
	d.openMemberAccounts(tenant, memberID)
	if _, err := d.ledger.Post(tenant, "contribution 2026-01", "fund:"+tenant+"|"+memberID,
		[]ledger.Posting{
			{AccountID: "custody-cash", Debit: amount},
			{AccountID: rsaAccount(memberID), Credit: amount},
		}); err != nil {
		t.Fatal(err)
	}
}

// makeScheduleDue back-dates a schedule's calendar so the daily job finds
// it due today: AdvanceNextRun from two months ago lands next_run_on in
// the (today−2mo, today−1mo] window — always past, whatever the monthday
// (the engine's documented "missed days skip" path).
func makeScheduleDue(t *testing.T, eng *annuity.Engine, tenant string, s annuity.Schedule) annuity.Schedule {
	t.Helper()
	upd, err := eng.AdvanceNextRun(tenant, s.ID, time.Now().UTC().AddDate(0, -2, 0))
	if err != nil {
		t.Fatal(err)
	}
	if upd.NextRunOn.After(time.Now().UTC()) {
		t.Fatalf("schedule not due after back-date: %v", upd.NextRunOn)
	}
	return upd
}

func TestJobAutopayCalendarRunPaysAndIdempotent(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	tenant := annuityTenant("ann-job")
	eng := annuityEngine()
	memberID := seedAutopayMember(d, tenant, "Due Monthly", "+2348000000051")
	fundRSA(t, d, tenant, memberID, money.NGN(2_000_000))

	s, err := eng.CreateSchedule(tenant, annuity.CreateScheduleInput{
		MemberID: memberID, Kind: annuity.FixedAmount, AmountKobo: koboPtrMain(money.NGN(50_000)),
		Monthday: 15, BankRef: "0123456789-GTB",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	due := makeScheduleDue(t, eng, tenant, s)
	runOn := due.NextRunOn

	before := len(d.ledger.Entries())
	sum := runAutopayCalJob(t, h, tenant)
	if sum.SchedulesDue != 1 || sum.Paid != 1 || sum.Failed != 0 ||
		sum.FailedPlatform != 0 || sum.Skipped != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	run, ok := eng.Run(tenant, s.ID, runOn)
	if !ok || run.Status != annuity.RunPaid {
		t.Fatalf("run = %+v, %v", run, ok)
	}
	ref := annuity.RunRef(s.ID, runOn)
	if run.LedgerRef != ref || !ledgerReferences(d.ledger, "autopay-cal:")[ref] {
		t.Fatalf("ledger ref not anchored: %+v", run)
	}
	// Exactly one payout entry posted; the RSA balance dropped by ₦50,000.
	if got := len(d.ledger.Entries()) - before; got != 1 {
		t.Fatalf("ledger entries +%d, want +1", got)
	}
	if bal := d.ledger.Balance(rsaAccount(memberID)); bal != money.NGN(1_950_000) {
		t.Fatalf("rsa balance = %d, want %d", bal, money.NGN(1_950_000))
	}
	// The calendar advanced past today (missed days skipped, not caught up).
	if after, _ := eng.Schedule(tenant, s.ID); !after.NextRunOn.After(time.Now().UTC().Truncate(24*time.Hour)) ||
		after.FailCount != 0 || after.LastRunAt == nil {
		t.Fatalf("schedule after run = %+v", after)
	}
	// WORM audit anchor for the payout.
	foundAudit := false
	for _, e := range d.audit.Events() {
		if e.TenantID == tenant && e.Action == "annuity.autopay_payout" && e.EntityID == ref {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("no annuity.autopay_payout WORM audit record")
	}

	// Idempotent re-run: nothing due anymore, no second posting.
	sum = runAutopayCalJob(t, h, tenant)
	if sum.SchedulesDue != 0 || sum.Paid != 0 || sum.Skipped != 0 {
		t.Fatalf("replay summary = %+v", sum)
	}
	if got := len(d.ledger.Entries()) - before; got != 1 {
		t.Fatalf("replay posted again: entries +%d", got)
	}

	// Staff gating: members may not trigger the job.
	if rr := doRole(t, h, http.MethodPost, "/api/v1/jobs/autopay-calendar-run", tenant, "", ""); rr.Code != 403 {
		t.Fatalf("non-staff job = %d, want 403", rr.Code)
	}
}

func TestJobAutopayCalendarRunPlatformGapAndInsufficient(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	tenant := annuityTenant("ann-gap")
	eng := annuityEngine()

	// m1: registry member with NO ledger accounts — a platform gap
	// (recorded FAILED, never counted toward auto-pause).
	m1 := seedAutopayMember(d, tenant, "No Account", "+2348000000052")
	s1, err := eng.CreateSchedule(tenant, annuity.CreateScheduleInput{
		MemberID: m1, Kind: annuity.PctBalance, PctMille: intPtrMain(5),
		Monthday: 10, BankRef: "ref-1",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	due1 := makeScheduleDue(t, eng, tenant, s1)

	// m2: funded below the fixed draw — a MEMBER-side failure that counts.
	m2 := seedAutopayMember(d, tenant, "Thin Pot", "+2348000000053")
	fundRSA(t, d, tenant, m2, money.NGN(100))
	s2, err := eng.CreateSchedule(tenant, annuity.CreateScheduleInput{
		MemberID: m2, Kind: annuity.FixedAmount, AmountKobo: koboPtrMain(money.NGN(500)),
		Monthday: 10, BankRef: "ref-2",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	due2 := makeScheduleDue(t, eng, tenant, s2)

	sum := runAutopayCalJob(t, h, tenant)
	if sum.SchedulesDue != 2 || sum.Paid != 0 || sum.Failed != 1 || sum.FailedPlatform != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	run1, ok := eng.Run(tenant, s1.ID, due1.NextRunOn)
	if !ok || run1.Status != annuity.RunFailed ||
		run1.FailureReason == "" {
		t.Fatalf("platform run = %+v, %v", run1, ok)
	}
	// Documented policy: the platform gap never moves the fail counter.
	after1, _ := eng.Schedule(tenant, s1.ID)
	if after1.FailCount != 0 || after1.Status != annuity.ScheduleActive {
		t.Fatalf("platform gap moved fail_count: %+v", after1)
	}
	run2, _ := eng.Run(tenant, s2.ID, due2.NextRunOn)
	if run2.Status != annuity.RunFailed {
		t.Fatalf("insufficient run = %+v", run2)
	}
	after2, _ := eng.Schedule(tenant, s2.ID)
	if after2.FailCount != 1 || after2.Status != annuity.ScheduleActive {
		t.Fatalf("insufficient funds must count once: %+v", after2)
	}
	// No payout posted for either schedule.
	for _, e := range d.ledger.Entries() {
		if e.Reference == annuity.RunRef(s1.ID, due1.NextRunOn) ||
			e.Reference == annuity.RunRef(s2.ID, due2.NextRunOn) {
			t.Fatalf("payout posted for failed run: %+v", e)
		}
	}
}

func koboPtrMain(v money.Kobo) *money.Kobo { return &v }
func intPtrMain(v int) *int                { return &v }

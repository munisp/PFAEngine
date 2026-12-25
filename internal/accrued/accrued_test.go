package accrued

// Wave 15 Track B: engine + factor-model tests. The expected kobo/factor
// values are hand-computed from the documented model in factors.go
// (verified independently of the implementation).

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// testParams are the documented assumptions used across the engine tests:
// 2% accrual, 10% salary escalation, 15% discount, retire 60, horizon 75
// (net rate 454 bps by the exact composition).
func testParams() Params {
	return Params{
		AccrualRateMille:    20,
		SalaryEscalationBps: 1000,
		DiscountBps:         1500,
		RetirementAge:       60,
		LifeExpectancyYears: 75,
	}
}

func date(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestFactorModelHandComputed(t *testing.T) {
	// Member: dob 1980-01-01 (age 40 at transition → T=20), exactly 20
	// years of service (2000-01-01 → 2020-01-01), salary ₦120,000/yr.
	row := Row{
		MemberRef:                "M-001",
		DOB:                      date("1980-01-01"),
		HireDate:                 date("2000-01-01"),
		TransitionDate:           date("2020-01-01"),
		TerminalAnnualSalaryKobo: 12_000_000, // ₦120,000
	}
	right, err := computeRight("t1", row.MemberRef, testParams(), row)
	if err != nil {
		t.Fatal(err)
	}
	// Service: 240 completed months → 20000 mille exactly.
	if right.ServiceYearsMille != 20_000 {
		t.Fatalf("service_years_mille = %d, want 20000", right.ServiceYearsMille)
	}
	// B = 12,000,000 × 20/1000 × 20000/1000 = 4,800,000 kobo (₦48,000/yr).
	if right.AnnualPensionKobo != 4_800_000 {
		t.Fatalf("annual pension = %d, want 4800000", right.AnnualPensionKobo)
	}
	// Hand-computed factors (×1e6 internally):
	//   F_esc = (1.10)^20  = 6,727,487 micro (per-year truncation)
	//   F_ann = a(15, 454bps) = 10,710,023 micro
	//   F_disc = (1.15)^-20 = 61,097 micro
	want := Factors{
		AnnuityFactorMille:    10710,
		EscalationFactorMille: 6727,
		DiscountFactorMille:   61,
	}
	if right.Factors != want {
		t.Fatalf("factors = %+v, want %+v", right.Factors, want)
	}
	// accrued = 4,800,000 × 6,727,487/1e6 × 10,710,023/1e6 × 61,097/1e6
	// (half-away-from-zero at each step) = 21,130,239 kobo.
	if right.AccruedKobo != 21_130_239 {
		t.Fatalf("accrued = %d, want 21130239", right.AccruedKobo)
	}
}

func TestFactorModelZeroService(t *testing.T) {
	// Hire on the transition date: zero completed months → B = 0 → the
	// whole accrued right is exactly 0 (no phantom liability).
	row := Row{
		MemberRef: "M-002", DOB: date("1980-01-01"),
		HireDate: date("2020-01-01"), TransitionDate: date("2020-01-01"),
		TerminalAnnualSalaryKobo: 12_000_000,
	}
	right, err := computeRight("t1", row.MemberRef, testParams(), row)
	if err != nil {
		t.Fatal(err)
	}
	if right.ServiceYearsMille != 0 || right.AnnualPensionKobo != 0 || right.AccruedKobo != 0 {
		t.Fatalf("zero-service right = %+v, want all zeros", right)
	}
}

func TestFactorModelRetirementAgeBoundary(t *testing.T) {
	// dob exactly retirement_age before the transition date → T = 0: both
	// deferral factors are exactly 1 (1000 mille), the annuity factor
	// stands alone.
	p := testParams()
	row := Row{
		MemberRef: "M-003", DOB: date("1960-01-01"),
		HireDate: date("1995-01-01"), TransitionDate: date("2020-01-01"), // 25y service
		TerminalAnnualSalaryKobo: 6_000_000,
	}
	right, err := computeRight("t1", row.MemberRef, p, row)
	if err != nil {
		t.Fatal(err)
	}
	if right.ServiceYearsMille != 25_000 {
		t.Fatalf("service_years_mille = %d, want 25000", right.ServiceYearsMille)
	}
	if right.Factors.EscalationFactorMille != 1000 || right.Factors.DiscountFactorMille != 1000 {
		t.Fatalf("T=0 factors = %+v, want esc/disc = 1000", right.Factors)
	}
	// B = 6,000,000 × 20/1000 × 25 = 3,000,000; accrued = B × F_ann =
	// 3,000,000 × 10,710,023/1e6 = 32,130,069.
	if right.AnnualPensionKobo != 3_000_000 {
		t.Fatalf("annual pension = %d, want 3000000", right.AnnualPensionKobo)
	}
	if right.AccruedKobo != 32_130_069 {
		t.Fatalf("accrued = %d, want 32130069", right.AccruedKobo)
	}
}

func TestFactorModelNetZeroFailsClosed(t *testing.T) {
	// discount == escalation → net rate 0 → ERROR (never a silent floor).
	p := testParams()
	p.DiscountBps = p.SalaryEscalationBps
	if err := p.Validate(); !errors.Is(err, ErrNetNonPositive) {
		t.Fatalf("validate = %v, want ErrNetNonPositive", err)
	}
	// discount < escalation likewise.
	p.DiscountBps = p.SalaryEscalationBps - 1
	if err := p.Validate(); !errors.Is(err, ErrNetNonPositive) {
		t.Fatalf("validate = %v, want ErrNetNonPositive", err)
	}
	if _, err := ComputeFactors(p, 10); !errors.Is(err, ErrNetNonPositive) {
		t.Fatalf("ComputeFactors = %v, want ErrNetNonPositive", err)
	}
	// And the run path rejects the batch.
	e := NewEngine()
	_, _, err := e.RunValuation("t1", "emp-1", p,
		[]Row{{MemberRef: "M", DOB: date("1980-01-01"),
			HireDate: date("2000-01-01"), TransitionDate: date("2020-01-01"),
			TerminalAnnualSalaryKobo: 1_000_000}}, "ada", time.Now())
	if !errors.Is(err, ErrNetNonPositive) {
		t.Fatalf("RunValuation = %v, want ErrNetNonPositive", err)
	}
}

func TestFactorModelHighRateSaturation(t *testing.T) {
	// 30%/yr escalation over T=50: (1.3)^50 ≈ ×497,929 → the factor
	// saturates at the documented ×10,000 ceiling (1e10 micro =
	// 10,000,000 mille) — deterministic, never overflowing.
	f := powUpMicro(3000, 50)
	if f != 10_000_000_000 {
		t.Fatalf("powUpMicro(3000, 50) = %d, want saturation 1e10", f)
	}
	if microToMille(f) != 10_000_000 {
		t.Fatalf("saturated mille = %d, want 10000000", microToMille(f))
	}
}

func TestFactorModelPerMillePrecision(t *testing.T) {
	// (1.10)^10 = 2.593740… → micro 2,593,740 → per-mille rounds half-up
	// to 2594 (the stored factor is display precision; the kobo math uses
	// the full micro factor).
	f := powUpMicro(1000, 10)
	if f != 2_593_740 {
		t.Fatalf("powUpMicro(1000, 10) = %d, want 2593740", f)
	}
	if got := microToMille(f); got != 2594 {
		t.Fatalf("mille = %d, want 2594", got)
	}
	// Half-up rounding at the .5 boundary.
	if got := microToMille(1500); got != 2 {
		t.Fatalf("microToMille(1500) = %d, want 2", got)
	}
	if got := microToMille(1499); got != 1 {
		t.Fatalf("microToMille(1499) = %d, want 1", got)
	}
	// ComputeFactors agrees with the run path on the same inputs.
	factors, err := ComputeFactors(testParams(), 20)
	if err != nil {
		t.Fatal(err)
	}
	want := Factors{AnnuityFactorMille: 10710, EscalationFactorMille: 6727, DiscountFactorMille: 61}
	if factors != want {
		t.Fatalf("ComputeFactors = %+v, want %+v", factors, want)
	}
}

func TestServiceYearsPartialMonths(t *testing.T) {
	// 2000-01-15 → 2020-06-14: 245 raw months, day 14 < 15 → 244
	// completed → 244×1000/12 = 20333 (truncated).
	if got := serviceYearsMille(date("2000-01-15"), date("2020-06-14")); got != 20_333 {
		t.Fatalf("serviceYearsMille = %d, want 20333", got)
	}
	// Inverted range clamps at 0 (validation rejects it upstream anyway).
	if got := serviceYearsMille(date("2020-01-01"), date("2000-01-01")); got != 0 {
		t.Fatalf("serviceYearsMille inverted = %d, want 0", got)
	}
}

func TestParamValidationEnvelope(t *testing.T) {
	good := testParams()
	if err := good.Validate(); err != nil {
		t.Fatalf("good params: %v", err)
	}
	cases := map[string]func(*Params){
		"accrual 0":     func(p *Params) { p.AccrualRateMille = 0 },
		"accrual >1000": func(p *Params) { p.AccrualRateMille = 1001 },
		"esc <0":        func(p *Params) { p.SalaryEscalationBps = -1 },
		"esc >3000":     func(p *Params) { p.SalaryEscalationBps = 3001 },
		"disc 0":        func(p *Params) { p.DiscountBps = 0 },
		"retire <50":    func(p *Params) { p.RetirementAge = 49 },
		"retire >75":    func(p *Params) { p.RetirementAge = 76 },
		"life <= retire": func(p *Params) {
			p.LifeExpectancyYears = p.RetirementAge
		},
		"life >120": func(p *Params) { p.LifeExpectancyYears = 121 },
	}
	for name, mutate := range cases {
		p := good
		mutate(&p)
		if err := p.Validate(); err == nil {
			t.Fatalf("%s: expected validation error", name)
		}
	}
}

// validRow returns a passing batch row.
func validRow(ref string) Row {
	return Row{
		MemberRef: ref, DOB: date("1980-01-01"),
		HireDate: date("2000-01-01"), TransitionDate: date("2020-01-01"),
		TerminalAnnualSalaryKobo: 12_000_000,
	}
}

func TestRunValuationLifecycleDualControl(t *testing.T) {
	eng := NewEngine()
	now := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	run, rights, err := eng.RunValuation("t1", "emp-1", testParams(),
		[]Row{validRow("M-001"), validRow("M-002")}, "ada", now)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusComputed || run.Members != 2 || run.ComputedBy != "ada" {
		t.Fatalf("run = %+v", run)
	}
	// Both members identical → total is 2× the hand-computed right.
	if run.TotalAccruedKobo != 2*21_130_239 {
		t.Fatalf("total = %d, want %d", run.TotalAccruedKobo, 2*21_130_239)
	}
	if len(rights) != 2 || rights[0].RunID != run.ID {
		t.Fatalf("rights = %+v", rights)
	}

	// Dual control: the computer cannot review their own run.
	if _, err := eng.ReviewRun("t1", run.ID, "ada", now); !errors.Is(err, ErrDualControl) {
		t.Fatalf("self-review = %v, want ErrDualControl", err)
	}
	// A different reviewer signs off.
	rev, err := eng.ReviewRun("t1", run.ID, "bello", now)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Status != StatusReviewed || rev.ReviewedBy != "bello" || rev.ReviewedAt == nil {
		t.Fatalf("reviewed run = %+v", rev)
	}
	// Idempotent re-review.
	if _, err := eng.ReviewRun("t1", run.ID, "bello", now); err != nil {
		t.Fatalf("re-review = %v, want idempotent nil", err)
	}
	// Submit only after review; idempotent re-submit; terminal after.
	sub, err := eng.SubmitRun("t1", run.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Status != StatusSubmitted || sub.SubmittedAt == nil {
		t.Fatalf("submitted run = %+v", sub)
	}
	if _, err := eng.SubmitRun("t1", run.ID, now); err != nil {
		t.Fatalf("re-submit = %v, want idempotent nil", err)
	}
	if _, err := eng.ReviewRun("t1", run.ID, "chi", now); !errors.Is(err, ErrRunTerminal) {
		t.Fatalf("review after submit = %v, want ErrRunTerminal", err)
	}

	// A merely-COMPUTED run cannot skip the review gate.
	run2, _, err := eng.RunValuation("t1", "emp-1", testParams(),
		[]Row{validRow("M-003")}, "ada", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SubmitRun("t1", run2.ID, now); !errors.Is(err, ErrNotReviewed) {
		t.Fatalf("submit unreviewed = %v, want ErrNotReviewed", err)
	}
	if _, err := eng.Run("t1", "avr-999"); err == false {
		// Run returns (Run, bool); unknown id must miss.
	} else {
		t.Fatal("unknown run lookup must miss")
	}
}

func TestRunValuationBatchValidation(t *testing.T) {
	eng := NewEngine()
	now := time.Now()
	// Empty batch, missing employer, duplicate ref, bad dates, bad salary.
	if _, _, err := eng.RunValuation("t1", "emp-1", testParams(), nil, "ada", now); !errors.Is(err, ErrNoRows) {
		t.Fatalf("empty batch = %v", err)
	}
	if _, _, err := eng.RunValuation("t1", "", testParams(), []Row{validRow("M")}, "ada", now); !errors.Is(err, ErrEmployerRequired) {
		t.Fatalf("no employer = %v", err)
	}
	if _, _, err := eng.RunValuation("t1", "emp-1", testParams(),
		[]Row{validRow("M"), validRow("M")}, "ada", now); !errors.Is(err, ErrDuplicateMemberRef) {
		t.Fatalf("dup ref = %v", err)
	}
	badDates := validRow("M")
	badDates.HireDate = badDates.DOB.AddDate(-1, 0, 0)
	if _, _, err := eng.RunValuation("t1", "emp-1", testParams(), []Row{badDates}, "ada", now); !errors.Is(err, ErrBadDates) {
		t.Fatalf("bad dates = %v", err)
	}
	badSalary := validRow("M")
	badSalary.TerminalAnnualSalaryKobo = 0
	if _, _, err := eng.RunValuation("t1", "emp-1", testParams(), []Row{badSalary}, "ada", now); !errors.Is(err, ErrBadSalary) {
		t.Fatalf("bad salary = %v", err)
	}
	noRef := validRow(" ")
	if _, _, err := eng.RunValuation("t1", "emp-1", testParams(), []Row{noRef}, "ada", now); !errors.Is(err, ErrMemberRefRequired) {
		t.Fatalf("blank ref = %v", err)
	}
	// All-or-nothing: a rejected batch leaves no runs behind.
	if got := eng.Runs("t1"); len(got) != 0 {
		t.Fatalf("rejected batches must not persist runs, got %+v", got)
	}
}

// submitSubmittedRun is a helper: one-member submitted run, accrued
// 21,130,239 kobo.
func submitRun(t *testing.T, eng *Engine, tenant, employer, ref string) Run {
	t.Helper()
	now := time.Now().UTC()
	run, _, err := eng.RunValuation(tenant, employer, testParams(),
		[]Row{validRow(ref)}, "ada", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReviewRun(tenant, run.ID, "bello", now); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SubmitRun(tenant, run.ID, now); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestRedeemNettingAndOverRedeem(t *testing.T) {
	eng := NewEngine()
	run := submitRun(t, eng, "t1", "emp-1", "M-001")

	// Redemptions only against SUBMITTED runs.
	run2, _, err := eng.RunValuation("t1", "emp-1", testParams(), []Row{validRow("M-009")}, "ada", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Redeem("t1", run2.ID, "M-009", 1); !errors.Is(err, ErrNotSubmitted) {
		t.Fatalf("redeem unreviewed = %v, want ErrNotSubmitted", err)
	}

	// Partial redemption nets Outstanding down.
	right, err := eng.Redeem("t1", run.ID, "M-001", 130_239)
	if err != nil {
		t.Fatal(err)
	}
	if right.RedeemedKobo != 130_239 || right.Remaining() != 21_000_000 {
		t.Fatalf("right after redeem = %+v", right)
	}
	got, ok := eng.Outstanding("t1", "emp-1")
	if !ok || got != 21_000_000 {
		t.Fatalf("outstanding = %d, %v; want 21000000, true", got, ok)
	}
	// Over-redeem fails closed; nothing is applied.
	if _, err := eng.Redeem("t1", run.ID, "M-001", 21_000_001); !errors.Is(err, ErrOverRedeem) {
		t.Fatalf("over-redeem = %v, want ErrOverRedeem", err)
	}
	if got, _ := eng.Outstanding("t1", "emp-1"); got != 21_000_000 {
		t.Fatalf("outstanding shifted after rejected redeem: %d", got)
	}
	// Exact redemption of the remainder is allowed; a further kobo is not.
	if _, err := eng.Redeem("t1", run.ID, "M-001", 21_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Redeem("t1", run.ID, "M-001", 1); !errors.Is(err, ErrOverRedeem) {
		t.Fatalf("post-exhaustion redeem = %v, want ErrOverRedeem", err)
	}
	if got, ok := eng.Outstanding("t1", "emp-1"); !ok || got != 0 {
		t.Fatalf("fully redeemed outstanding = %d, %v; want 0, true", got, ok)
	}
	// Validation: non-positive amount, unknown member, unknown run.
	if _, err := eng.Redeem("t1", run.ID, "M-001", 0); !errors.Is(err, ErrBadRedeemAmount) {
		t.Fatalf("zero redeem = %v", err)
	}
	if _, err := eng.Redeem("t1", run.ID, "M-404", 1); !errors.Is(err, ErrRightNotFound) {
		t.Fatalf("unknown member = %v", err)
	}
	if _, err := eng.Redeem("t1", "avr-404", "M-001", 1); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("unknown run = %v", err)
	}
}

func TestOutstandingFailClosedNoRun(t *testing.T) {
	eng := NewEngine()
	// No run at all: ok=false — the RBBRFA seam must not treat "no
	// valuation" as a zero liability.
	if got, ok := eng.Outstanding("t1", "emp-1"); ok || got != 0 {
		t.Fatalf("no-run outstanding = %d, %v; want 0, false", got, ok)
	}
	// A run that is COMPUTED/REVIEWED but not SUBMITTED still fails closed.
	run, _, err := eng.RunValuation("t1", "emp-1", testParams(), []Row{validRow("M-001")}, "ada", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := eng.Outstanding("t1", "emp-1"); ok {
		t.Fatal("COMPUTED run must not count toward outstanding")
	}
	if _, err := eng.ReviewRun("t1", run.ID, "bello", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := eng.Outstanding("t1", "emp-1"); ok {
		t.Fatal("REVIEWED run must not count toward outstanding")
	}
	// Other employers / tenants are isolated.
	submitRun(t, eng, "t1", "emp-2", "M-100")
	if got, ok := eng.Outstanding("t1", "emp-2"); !ok || got != 21_130_239 {
		t.Fatalf("emp-2 outstanding = %d, %v", got, ok)
	}
	if _, ok := eng.Outstanding("t2", "emp-2"); ok {
		t.Fatal("tenant isolation: t2 must not see t1's runs")
	}
	if _, ok := eng.Outstanding("t1", "emp-1"); ok {
		t.Fatal("employer isolation: emp-1 has no SUBMITTED run")
	}
	// After submit the run counts.
	if _, err := eng.SubmitRun("t1", run.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, ok := eng.Outstanding("t1", "emp-1"); !ok || got != 21_130_239 {
		t.Fatalf("post-submit outstanding = %d, %v", got, ok)
	}
}

// fakeRepo is the in-memory accrued.Repo test double capturing
// write-through calls.
type fakeRepo struct {
	mu     sync.Mutex
	runs   map[string]Run
	rights map[string]Right
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{runs: map[string]Run{}, rights: map[string]Right{}}
}

func (f *fakeRepo) SaveRun(_ context.Context, r Run) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[r.TenantID+"|"+r.ID] = r
	return nil
}

func (f *fakeRepo) SaveRight(_ context.Context, r Right) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rights[r.TenantID+"|"+r.RunID+"|"+r.MemberRef] = r
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, tenantID string) ([]Run, []Right, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var runs []Run
	for _, r := range f.runs {
		if r.TenantID == tenantID {
			runs = append(runs, r)
		}
	}
	var rights []Right
	for _, r := range f.rights {
		if r.TenantID == tenantID {
			rights = append(rights, r)
		}
	}
	return runs, rights, nil
}

func TestRestoreDBWinsAndSeqAdvance(t *testing.T) {
	repo := newFakeRepo()
	eng := NewEngine()
	eng.AttachRepo(repo)
	run := submitRun(t, eng, "t1", "emp-1", "M-001")
	if _, err := eng.Redeem("t1", run.ID, "M-001", 130_239); err != nil {
		t.Fatal(err)
	}

	// A fresh engine restores the same state from the repo (DB wins).
	eng2 := NewEngine()
	eng2.AttachRepo(repo)
	if err := eng2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !eng2.Restored("t1") {
		t.Fatal("tenant must be marked restored")
	}
	got, ok := eng2.Outstanding("t1", "emp-1")
	if !ok || got != 21_000_000 {
		t.Fatalf("restored outstanding = %d, %v; want 21000000, true", got, ok)
	}
	restored, ok := eng2.Run("t1", run.ID)
	if !ok || restored.Status != StatusSubmitted || restored.ReviewedBy != "bello" {
		t.Fatalf("restored run = %+v, %v", restored, ok)
	}
	rights := eng2.Rights("t1", run.ID)
	if len(rights) != 1 || rights[0].RedeemedKobo != 130_239 {
		t.Fatalf("restored rights = %+v", rights)
	}
	// The id counter advanced past the restored id: a post-restore
	// valuation never collides.
	run2, _, err := eng2.RunValuation("t1", "emp-1", testParams(), []Row{validRow("M-002")}, "ada", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if run2.ID == run.ID {
		t.Fatalf("post-restore id collision: %s", run2.ID)
	}
	// Restore is idempotent per tenant and in-memory-only entries the DB
	// does not know are kept.
	if err := eng2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := eng2.Run("t1", run2.ID); !ok {
		t.Fatal("re-restore must keep in-memory-only runs")
	}
	// Nil repo: restore is a no-op.
	eng3 := NewEngine()
	if err := eng3.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if eng3.Restored("t1") {
		t.Fatal("nil-repo restore must not mark restored")
	}
}

func TestMoneyNeverNegative(t *testing.T) {
	// Determinism: identical inputs always produce identical kobo.
	a, errA := computeRight("t1", "M", testParams(), validRow("M"))
	b, errB := computeRight("t1", "M", testParams(), validRow("M"))
	if errA != nil || errB != nil || a != b {
		t.Fatalf("non-deterministic: %+v vs %+v (%v, %v)", a, b, errA, errB)
	}
	if a.AccruedKobo < 0 {
		t.Fatal("accrued right must never be negative")
	}
}

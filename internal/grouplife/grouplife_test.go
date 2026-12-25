package grouplife

// Wave 12 (Track B) engine tests: PRA s.4(5) register — registration
// validation (premium paid at commencement, dates), one-ACTIVE-per-employer
// supersession, the statutory 3x coverage check (incl. overflow-safe huge
// numbers and the no-payroll-data fail-closed gap), the daily expiry sweep,
// the renewal window, staff verification, DB-wins Restore, and the PCC
// PolicyChecker seam.

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

var (
	glNow   = time.Date(2026, 11, 16, 10, 30, 0, 0, time.UTC)
	glStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	glEnd   = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
)

func goodInput(employerID string) RegisterPolicyInput {
	return RegisterPolicyInput{
		EmployerID: employerID, InsurerName: "Leadway Assurance", InsurerLicence: "NAICOM-042",
		PolicyNumber: "GL-2026-001", CoverageKobo: money.NGN(360_000_000), PremiumKobo: money.NGN(1_200_000),
		EmployeesCovered: 42, StartsOn: glStart, ExpiresOn: glEnd,
	}
}

func TestRegisterPolicyValidation(t *testing.T) {
	e := NewEngine()
	// Premium must be paid at commencement (PRA s.4(5)).
	in := goodInput("emp-1")
	in.PremiumKobo = 0
	if _, _, err := e.RegisterPolicy("t1", in); !errors.Is(err, ErrPremiumUnpaid) {
		t.Fatalf("zero premium: got %v, want %v", err, ErrPremiumUnpaid)
	}
	in.PremiumKobo = -5
	if _, _, err := e.RegisterPolicy("t1", in); !errors.Is(err, ErrPremiumUnpaid) {
		t.Fatalf("negative premium: got %v, want %v", err, ErrPremiumUnpaid)
	}
	// Dates: expires_on must be after starts_on.
	in = goodInput("emp-1")
	in.ExpiresOn = glStart
	if _, _, err := e.RegisterPolicy("t1", in); !errors.Is(err, ErrBadDates) {
		t.Fatalf("equal dates: got %v, want %v", err, ErrBadDates)
	}
	// Insurer + policy number required.
	in = goodInput("emp-1")
	in.PolicyNumber = ""
	if _, _, err := e.RegisterPolicy("t1", in); !errors.Is(err, ErrInsurerRequired) {
		t.Fatalf("missing policy number: got %v, want %v", err, ErrInsurerRequired)
	}
}

func TestRegisterPolicyAutoSupersede(t *testing.T) {
	e := NewEngine()
	p1, sup, err := e.RegisterPolicy("t1", goodInput("emp-1"))
	if err != nil {
		t.Fatal(err)
	}
	if sup != nil || p1.Status != Active || p1.ID != "glp-1" {
		t.Fatalf("first register = %+v superseded=%+v", p1, sup)
	}
	in2 := goodInput("emp-1")
	in2.PolicyNumber = "GL-2026-002"
	p2, sup, err := e.RegisterPolicy("t1", in2)
	if err != nil {
		t.Fatal(err)
	}
	if sup == nil || sup.ID != p1.ID || sup.Status != Superseded || sup.SupersededBy != p2.ID {
		t.Fatalf("superseded = %+v", sup)
	}
	// Exactly one ACTIVE policy survives; history retains both.
	cur, ok := e.Current("t1", "emp-1")
	if !ok || cur.ID != p2.ID {
		t.Fatalf("current = %+v, %v", cur, ok)
	}
	hist := e.History("t1", "emp-1")
	if len(hist) != 2 {
		t.Fatalf("history = %d policies, want 2", len(hist))
	}
	// A second employer is unaffected.
	if _, _, err := e.RegisterPolicy("t1", goodInput("emp-2")); err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.Current("t1", "emp-1"); cur.Status != Active {
		t.Fatalf("emp-1 current flipped: %+v", cur)
	}
}

func TestCoverageCheck3xMath(t *testing.T) {
	e := NewEngine()
	if _, _, err := e.RegisterPolicy("t1", goodInput("emp-1")); err != nil {
		t.Fatal(err)
	}
	emolument := money.NGN(120_000_000) // ₦120m total annual emolument
	res := e.CoverageCheckAsOf("t1", "emp-1", emolument, glNow)
	if !res.Covered || res.DataGap || res.ShortfallKobo != 0 {
		t.Fatalf("3x covered: %+v", res)
	}
	if res.RequiredKobo != emolument*3 {
		t.Fatalf("required = %d, want %d", res.RequiredKobo, emolument*3)
	}
	// One kobo short of 3x fails with the exact shortfall.
	res = e.CoverageCheckAsOf("t1", "emp-1", emolument+1, glNow)
	if res.Covered || res.ShortfallKobo != 3 {
		t.Fatalf("1 kobo short: %+v", res)
	}
	// No policy: uncovered, shortfall = full requirement.
	res = e.CoverageCheckAsOf("t1", "emp-none", emolument, glNow)
	if res.Covered || res.Policy != nil || res.ShortfallKobo != emolument*3 || res.DataGap {
		t.Fatalf("no policy: %+v", res)
	}
	// Expired (lapsed, unswept) cover does not count.
	past := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	res = e.CoverageCheckAsOf("t1", "emp-1", emolument, past)
	if res.Covered || res.ShortfallKobo != emolument*3 {
		t.Fatalf("lapsed policy: %+v", res)
	}
}

func TestCoverageCheckOverflowSafe(t *testing.T) {
	e := NewEngine()
	in := goodInput("emp-huge")
	in.CoverageKobo = money.Kobo(math.MaxInt64)
	if _, _, err := e.RegisterPolicy("t1", in); err != nil {
		t.Fatal(err)
	}
	// 3x would overflow int64: required saturates at MaxInt64 instead of
	// wrapping negative (a wrapped negative would vacuously "cover").
	huge := money.Kobo(math.MaxInt64/3 + 1)
	res := e.CoverageCheckAsOf("t1", "emp-huge", huge, glNow)
	if res.RequiredKobo != money.Kobo(math.MaxInt64) {
		t.Fatalf("required = %d, want saturated %d", res.RequiredKobo, int64(math.MaxInt64))
	}
	if res.RequiredKobo < 0 {
		t.Fatal("required wrapped negative — not overflow-safe")
	}
	// Coverage one kobo below the saturated requirement fails.
	in2 := goodInput("emp-huge2")
	in2.CoverageKobo = money.Kobo(math.MaxInt64 - 1)
	if _, _, err := e.RegisterPolicy("t1", in2); err != nil {
		t.Fatal(err)
	}
	res = e.CoverageCheckAsOf("t1", "emp-huge2", huge, glNow)
	if res.Covered || res.ShortfallKobo != 1 {
		t.Fatalf("saturated shortfall: %+v", res)
	}
}

func TestCoverageCheckNoPayrollDataFailsClosed(t *testing.T) {
	e := NewEngine()
	if _, _, err := e.RegisterPolicy("t1", goodInput("emp-1")); err != nil {
		t.Fatal(err)
	}
	// No payroll data (total <= 0): covered=false, required_kobo=0,
	// data_gap=true — honest fail-closed, never a vacuous pass. The
	// current policy is still returned for context.
	res := e.CoverageCheck("t1", "emp-1", 0)
	if res.Covered || res.RequiredKobo != 0 || !res.DataGap || res.Policy == nil {
		t.Fatalf("data gap: %+v", res)
	}
	res = e.CoverageCheck("t1", "emp-none", -1)
	if res.Covered || !res.DataGap || res.Policy != nil {
		t.Fatalf("data gap no policy: %+v", res)
	}
}

func TestExpireSweep(t *testing.T) {
	e := NewEngine()
	lapsed := goodInput("emp-old")
	lapsed.StartsOn = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	lapsed.ExpiresOn = time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	if _, _, err := e.RegisterPolicy("t1", lapsed); err != nil {
		t.Fatal(err)
	}
	// Expires on the sweep day itself: valid THROUGH expires_on.
	today := goodInput("emp-today")
	today.ExpiresOn = dayOf(glNow)
	if _, _, err := e.RegisterPolicy("t1", today); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RegisterPolicy("t1", goodInput("emp-live")); err != nil {
		t.Fatal(err)
	}

	expired := e.ExpireSweep("t1", glNow)
	if len(expired) != 1 || expired[0].EmployerID != "emp-old" || expired[0].Status != Expired {
		t.Fatalf("expired = %+v", expired)
	}
	// Idempotent: a re-run transitions nothing twice.
	if again := e.ExpireSweep("t1", glNow); len(again) != 0 {
		t.Fatalf("re-run expired = %+v", again)
	}
	// The expiring-today policy is valid THROUGH its expires_on date.
	if !e.ValidAt("t1", "emp-today", glNow) {
		t.Fatal("emp-today must be valid through its expires_on date")
	}
	// The employer with the expiring-today policy lapses tomorrow.
	expired = e.ExpireSweep("t1", glNow.AddDate(0, 0, 1))
	if len(expired) != 1 || expired[0].EmployerID != "emp-today" {
		t.Fatalf("next-day expired = %+v", expired)
	}
	// Valid() follows the lapse.
	if e.Valid("t1", "emp-old") {
		t.Fatal("emp-old still Valid after expiry")
	}
}

func TestRenewalDueWindow(t *testing.T) {
	e := NewEngine()
	soon := goodInput("emp-soon")
	soon.ExpiresOn = dayOf(glNow).AddDate(0, 0, 10)
	if _, _, err := e.RegisterPolicy("t1", soon); err != nil {
		t.Fatal(err)
	}
	later := goodInput("emp-later")
	later.ExpiresOn = dayOf(glNow).AddDate(0, 0, 60)
	if _, _, err := e.RegisterPolicy("t1", later); err != nil {
		t.Fatal(err)
	}
	due := e.RenewalDue("t1", 30, glNow)
	if len(due) != 1 || due[0].EmployerID != "emp-soon" {
		t.Fatalf("30d window = %+v", due)
	}
	if due := e.RenewalDue("t1", 5, glNow); len(due) != 0 {
		t.Fatalf("5d window = %+v", due)
	}
	// Expired policies never appear in the renewal window.
	e.ExpireSweep("t1", glNow.AddDate(0, 0, 90))
	if due := e.RenewalDue("t1", 120, glNow); len(due) != 0 {
		t.Fatalf("post-sweep window = %+v", due)
	}
}

func TestVerify(t *testing.T) {
	e := NewEngine()
	p, _, err := e.RegisterPolicy("t1", goodInput("emp-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Verify("t1", p.ID, "", glNow); !errors.Is(err, ErrVerifierRequired) {
		t.Fatalf("blank verifier: got %v", err)
	}
	if _, err := e.Verify("t1", "glp-999", "staff-1", glNow); !errors.Is(err, ErrPolicyNotFound) {
		t.Fatalf("unknown id: got %v", err)
	}
	v, err := e.Verify("t1", p.ID, "staff-1", glNow)
	if err != nil {
		t.Fatal(err)
	}
	if v.VerifiedBy != "staff-1" || v.VerifiedAt == nil || !v.VerifiedAt.Equal(glNow) {
		t.Fatalf("verified = %+v", v)
	}
	// Terminal policies reject verification.
	if _, err := e.Cancel("t1", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Verify("t1", p.ID, "staff-2", glNow); !errors.Is(err, ErrNotActive) {
		t.Fatalf("cancelled verify: got %v", err)
	}
}

// fakeRepo is the in-memory Repo test double (records every write-through).
type fakeRepo struct {
	mu    sync.Mutex
	saved map[string]Policy
}

func newFakeRepo() *fakeRepo { return &fakeRepo{saved: map[string]Policy{}} }

func (f *fakeRepo) Save(_ context.Context, p Policy) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved[p.TenantID+"|"+p.ID] = p
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, tenant string) ([]Policy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Policy
	for k, p := range f.saved {
		if p.TenantID == tenant {
			out = append(out, p)
		}
		_ = k
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func TestWriteThroughAndRestoreDBWins(t *testing.T) {
	repo := newFakeRepo()
	e := NewEngine()
	e.AttachRepo(repo)
	p, _, err := e.RegisterPolicy("t1", goodInput("emp-1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := repo.saved["t1|"+p.ID]; got.Status != Active {
		t.Fatalf("write-through = %+v", got)
	}

	// A second engine (the other service replica) restores DB-wins and
	// transitions state; the first engine's Restore picks the transition up.
	e2 := NewEngine()
	e2.AttachRepo(repo)
	if err := e2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !e2.ValidAt("t1", "emp-1", glNow) {
		t.Fatal("restored engine lost the active policy")
	}
	e2.ExpireSweep("t1", glNow.AddDate(1, 0, 0)) // expires in the durable repo
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.Current("t1", "emp-1"); cur.ID != "" {
		t.Fatalf("expired policy still ACTIVE after DB-wins restore: %+v", cur)
	}

	// Restore bumps the id counter: a post-restore registration never
	// collides with the restored glp-<n> ids.
	p2, _, err := e.RegisterPolicy("t1", goodInput("emp-2"))
	if err != nil {
		t.Fatal(err)
	}
	if p2.ID == p.ID {
		t.Fatalf("id collision after restore: %s", p2.ID)
	}
	// Restored flag flips only after a successful restore.
	if !e.Restored("t1") {
		t.Fatal("Restored(t1) = false after successful restore")
	}
}

func TestRestoreNilRepoNoop(t *testing.T) {
	e := NewEngine()
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if e.Restored("t1") {
		t.Fatal("nil repo must not mark restored")
	}
	var nilChecker PolicyChecker
	if nilChecker.GroupLifeValid(context.Background(), "t1", "emp-1") {
		t.Fatal("nil PolicyChecker must fail closed")
	}
}

func TestPolicyCheckerSeam(t *testing.T) {
	e := NewEngine()
	checker := PolicyChecker{Engine: e}
	if checker.GroupLifeValid(context.Background(), "t1", "emp-1") {
		t.Fatal("no policy must be invalid")
	}
	lapsed := goodInput("emp-1")
	lapsed.ExpiresOn = time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	lapsed.StartsOn = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := e.RegisterPolicy("t1", lapsed); err != nil {
		t.Fatal(err)
	}
	if checker.GroupLifeValid(context.Background(), "t1", "emp-1") {
		t.Fatal("lapsed policy must be invalid for PCC")
	}
	if _, _, err := e.RegisterPolicy("t1", goodInput("emp-1")); err != nil {
		t.Fatal(err)
	}
	if !checker.GroupLifeValid(context.Background(), "t1", "emp-1") {
		t.Fatal("live policy must be valid for PCC")
	}
}

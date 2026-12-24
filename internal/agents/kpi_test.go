package agents

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/fees"
	"github.com/munisp/pfaengine/internal/money"
)

// setupKPIAgent accredits one agent and enrols n RSAs (rsa-0..rsa-(n-1))
// inside the 2026-Q4 window.
func setupKPIAgent(t *testing.T, e *Engine, enrolled int) Agent {
	t.Helper()
	a := e.Accredit("t1", "KPI Agent", "0801", "LA", 250, now)
	inWindow := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	for i := 0; i < enrolled; i++ {
		rsa := rsaN(i)
		if _, err := e.Enrol("t1", a.ID, rsa, "Member", "0802", "trader", inWindow); err != nil {
			t.Fatalf("enrol %s: %v", rsa, err)
		}
	}
	return a
}

func rsaN(i int) string {
	return "rsa-" + string(rune('0'+i/100)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10))
}

func contributeN(t *testing.T, e *Engine, agentID string, n int) {
	t.Helper()
	at := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		if _, err := e.RecordContribution("t1", agentID, rsaN(i), money.NGN(5000), at); err != nil {
			t.Fatalf("contribute %d: %v", i, err)
		}
	}
}

func withdrawN(t *testing.T, e *Engine, agentID string, n int) {
	t.Helper()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		if _, err := e.RecordContingencyWithdrawal("t1", agentID, rsaN(i), at); err != nil {
			t.Fatalf("withdraw %d: %v", i, err)
		}
	}
}

// Band A edge: exactly 100 enrolments, exactly 70% contributing, exactly
// 5% contingency-withdrawal rate. Bonus must be exactly 40% of the
// management-based fees (the circular's maximum).
func TestKPIBandAExactEdges(t *testing.T) {
	e := NewEngine()
	a := setupKPIAgent(t, e, 100)
	contributeN(t, e, a.ID, 70)
	withdrawN(t, e, a.ID, 5)

	o, err := e.MeasureKPI("t1", a.ID, "2026-Q4")
	if err != nil {
		t.Fatal(err)
	}
	if o.Enrolments != 100 || o.EligibleBase != 100 || o.Contributors != 70 || o.Withdrawals != 5 {
		t.Fatalf("observation: %+v", o)
	}
	if o.ContributionRateBps != 7000 || o.WithdrawalRateBps != 500 {
		t.Fatalf("rates: %+v", o)
	}
	if o.Band() != BandA {
		t.Fatalf("band: %s", o.Band())
	}
	mgmt := money.NGN(1_000_000) // management-based fees on mobilised AUM
	as, err := e.AssessKPI("t1", a.ID, "2026-Q4", mgmt, now)
	if err != nil {
		t.Fatal(err)
	}
	if as.Band != BandA || as.MultiplierBps != MultiplierBandA || as.BonusPct != 40 {
		t.Fatalf("assessment: %+v", as)
	}
	if want := money.NGN(400_000); as.BonusKobo != want {
		t.Fatalf("bonus %s, want %s", as.BonusKobo.Naira(), want.Naira())
	}
	// The bonus is a NEW WORM commission entry annexed to the period.
	if as.BonusCommissionID == "" {
		t.Fatal("bonus commission entry missing")
	}
	if got := e.BonusTotal("t1", a.ID); got != money.NGN(400_000) {
		t.Fatalf("bonus total: %s", got.Naira())
	}
	if got := e.CommissionTotal("t1", a.ID); got != money.NGN(400_000) {
		t.Fatalf("commission total: %s", got.Naira())
	}
}

// One notch below Band A on enrolments (99 < 100) still earns Band B when
// the other thresholds hold: 1.0x multiplier, 20% bonus.
func TestKPIBandBBelowStretch(t *testing.T) {
	e := NewEngine()
	a := setupKPIAgent(t, e, 99)
	contributeN(t, e, a.ID, 40) // 4040 bps >= 4000
	withdrawN(t, e, a.ID, 5)    // ceil(50000/99) = 506 bps <= 1000

	o, err := e.MeasureKPI("t1", a.ID, "2026-Q4")
	if err != nil {
		t.Fatal(err)
	}
	if o.ContributionRateBps != 4040 || o.WithdrawalRateBps != 506 {
		t.Fatalf("rates: %+v", o)
	}
	if o.Band() != BandB {
		t.Fatalf("band: %s", o.Band())
	}
	as, err := e.AssessKPI("t1", a.ID, "2026-Q4", money.NGN(1_000_000), now)
	if err != nil {
		t.Fatal(err)
	}
	if as.Band != BandB || as.MultiplierBps != MultiplierBandB || as.BonusKobo != money.NGN(200_000) {
		t.Fatalf("assessment: %+v", as)
	}
}

// The withdrawal gates: >10% forfeits the bonus but keeps the band
// multiplier; >20% additionally forces the 0.50x floor even with stretch
// enrolment and contribution KPIs. Boundary: exactly 20% is NOT hard
// gated (but the bonus gate at 10% still bites).
func TestKPIWithdrawalGates(t *testing.T) {
	// Bonus gate: 15/100 = exactly 1500 bps > 1000 -> bonus 0, band kept.
	e := NewEngine()
	a := setupKPIAgent(t, e, 100)
	contributeN(t, e, a.ID, 70)
	withdrawN(t, e, a.ID, 15)
	o, _ := e.MeasureKPI("t1", a.ID, "2026-Q4")
	if o.WithdrawalRateBps != 1500 || o.Band() != BandA || !o.BonusGated() || o.HardGated() {
		t.Fatalf("bonus-gate observation: %+v", o)
	}
	as, err := e.AssessKPI("t1", a.ID, "2026-Q4", money.NGN(1_000_000), now)
	if err != nil {
		t.Fatal(err)
	}
	if as.Band != BandA || as.MultiplierBps != MultiplierBandA ||
		as.BonusKobo != 0 || as.BonusCommissionID != "" || !as.BonusGated || as.HardGated {
		t.Fatalf("bonus-gated assessment: %+v", as)
	}

	// Hard gate: 31/150 = ceil(2066.6) = 2067 bps > 2000 -> 0.50x floor.
	e2 := NewEngine()
	a2 := setupKPIAgent(t, e2, 150)
	contributeN(t, e2, a2.ID, 140)
	withdrawN(t, e2, a2.ID, 31)
	o2, _ := e2.MeasureKPI("t1", a2.ID, "2026-Q4")
	if o2.WithdrawalRateBps != 2067 || o2.Band() != BandA || !o2.HardGated() {
		t.Fatalf("hard-gate observation: %+v", o2)
	}
	as2, err := e2.AssessKPI("t1", a2.ID, "2026-Q4", money.NGN(1_000_000), now)
	if err != nil {
		t.Fatal(err)
	}
	if as2.Band != BandA || as2.MultiplierBps != MultiplierBandC || as2.BonusKobo != 0 || !as2.HardGated {
		t.Fatalf("hard-gated assessment: %+v", as2)
	}

	// Exactly at the hard-gate boundary: 30/150 = 2000 bps -> not hard
	// gated (keeps 1.25x), but still bonus-gated (>10%).
	e3 := NewEngine()
	a3 := setupKPIAgent(t, e3, 150)
	contributeN(t, e3, a3.ID, 140)
	withdrawN(t, e3, a3.ID, 30)
	o3, _ := e3.MeasureKPI("t1", a3.ID, "2026-Q4")
	if o3.WithdrawalRateBps != 2000 || o3.HardGated() || !o3.BonusGated() {
		t.Fatalf("boundary observation: %+v", o3)
	}
	as3, err := e3.AssessKPI("t1", a3.ID, "2026-Q4", money.NGN(1_000_000), now)
	if err != nil {
		t.Fatal(err)
	}
	if as3.MultiplierBps != MultiplierBandA || as3.BonusKobo != 0 {
		t.Fatalf("boundary assessment: %+v", as3)
	}
}

// Rate rounding: contribution rate rounds DOWN (3333, not 3334) so a
// marginal book cannot be rounded up into Band B; an empty base has both
// rates at zero and lands in Band C.
func TestKPIRateRounding(t *testing.T) {
	e := NewEngine()
	a := setupKPIAgent(t, e, 3)
	contributeN(t, e, a.ID, 1)
	o, _ := e.MeasureKPI("t1", a.ID, "2026-Q4")
	if o.ContributionRateBps != 3333 {
		t.Fatalf("contribution rate must round down: %+v", o)
	}
	if o.Band() != BandC {
		t.Fatalf("band: %s", o.Band())
	}
	// Empty base: zero rates, Band C, zero bonus — never a divide-by-zero.
	e2 := NewEngine()
	a2 := e2.Accredit("t1", "Idle", "0809", "KD", 250, now)
	o2, _ := e2.MeasureKPI("t1", a2.ID, "2026-Q4")
	if o2.EligibleBase != 0 || o2.ContributionRateBps != 0 || o2.WithdrawalRateBps != 0 || o2.Band() != BandC {
		t.Fatalf("empty base: %+v", o2)
	}
	as, err := e2.AssessKPI("t1", a2.ID, "2026-Q4", money.NGN(500_000), now)
	if err != nil || as.BonusKobo != 0 {
		t.Fatalf("idle agent assessment: %+v err=%v", as, err)
	}
}

// WORM: a second assessment for the same (agent, period) returns the
// stored assessment with ErrKPIAssessed and never appends a second bonus.
func TestKPIAssessmentWORM(t *testing.T) {
	e := NewEngine()
	a := setupKPIAgent(t, e, 100)
	contributeN(t, e, a.ID, 70)
	withdrawN(t, e, a.ID, 5)
	first, err := e.AssessKPI("t1", a.ID, "2026-Q4", money.NGN(1_000_000), now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.AssessKPI("t1", a.ID, "2026-Q4", money.NGN(9_000_000), now)
	if err != ErrKPIAssessed {
		t.Fatalf("second assessment must be refused: %v", err)
	}
	if second.ID != first.ID || second.BonusKobo != first.BonusKobo {
		t.Fatalf("second: %+v", second)
	}
	if got := e.BonusTotal("t1", a.ID); got != money.NGN(400_000) {
		t.Fatalf("bonus must not double-pay: %s", got.Naira())
	}
	// The next quarter assesses independently.
	third, err := e.AssessKPI("t1", a.ID, "2027-Q1", money.NGN(100_000), now)
	if err != nil || third.ID == first.ID {
		t.Fatalf("Q1 assessment: %+v err=%v", third, err)
	}
}

// Activity integrity: KPI activity must attach to the agent's own
// mobilised book.
func TestKPIActivityIntegrity(t *testing.T) {
	e := NewEngine()
	a := e.Accredit("t1", "A", "0", "LA", 250, now)
	if _, err := e.RecordContribution("t1", a.ID, "ghost-rsa", money.NGN(1), now); err != ErrNotMobilised {
		t.Fatalf("unmobilised RSA: %v", err)
	}
	if _, err := e.RecordContingencyWithdrawal("t1", a.ID, "ghost-rsa", now); err != ErrNotMobilised {
		t.Fatalf("unmobilised RSA withdrawal: %v", err)
	}
	if _, err := e.RecordContribution("t1", "ghost", "rsa-x", money.NGN(1), now); err != ErrNoAgent {
		t.Fatalf("unknown agent: %v", err)
	}
	if _, err := e.RecordContribution("t1", a.ID, "rsa-x", 0, now); err == nil {
		t.Fatal("zero/negative contribution must fail before the book check")
	}
	if _, err := e.MeasureKPI("t1", a.ID, "2026-11"); err != ErrBadPeriod {
		t.Fatalf("bad period: %v", err)
	}
	if _, err := e.AssessKPI("t1", a.ID, "2026-Q4", -1, now); err != ErrBadAmount {
		t.Fatalf("negative management fees: %v", err)
	}
}

// fees.APABonusAccrual: the 40% cap is exact and unbreakable from above.
func TestAPABonusCapExact(t *testing.T) {
	mgmt := money.NGN(1_000_000)
	if got := fees.APABonusAccrual(mgmt, 40); got != money.NGN(400_000) {
		t.Fatalf("40%% exact: %s", got.Naira())
	}
	if got := fees.APABonusAccrual(mgmt, 41); got != money.NGN(400_000) {
		t.Fatalf("above cap must clamp: %s", got.Naira())
	}
	if got := fees.APABonusAccrual(mgmt, 99); got != money.NGN(400_000) {
		t.Fatalf("99%% must clamp to 40%%: %s", got.Naira())
	}
	if got := fees.APABonusAccrual(mgmt, -5); got != 0 {
		t.Fatalf("negative pct must clamp to zero: %s", got.Naira())
	}
	// Daily management-fee accrual is the shared asset-based machinery:
	// ₦100m mobilised AUM at 150 bps/yr -> ₦100m*150/10000/365 per day.
	day := fees.APAManagementFeesDaily(money.NGN(100_000_000), 150)
	if day <= 0 {
		t.Fatalf("daily accrual: %s", day.Naira())
	}
}

// Rehydration: KPI activity and assessments restore idempotently and the
// shared ID sequence never collides afterwards.
func TestKPIRehydrate(t *testing.T) {
	e := NewEngine()
	act := Activity{ID: "aga-000090", TenantID: "t1", AgentID: "agt-000001",
		RSAID: "rsa-1", Kind: ActivityContribution, Amount: money.NGN(100), At: now}
	asm := KPIAssessment{ID: "agk-000091", TenantID: "t1", AgentID: "agt-000001",
		Period: "2026-Q4", Band: BandA, MultiplierBps: MultiplierBandA,
		BonusKobo: money.NGN(10), AssessedAt: now}
	for i := 0; i < 2; i++ {
		e.LoadActivity(act)
		e.LoadKPIAssessment(asm)
	}
	if len(e.activities) != 1 {
		t.Fatalf("activity rehydrate not idempotent: %d", len(e.activities))
	}
	got, ok := e.Assessment("t1", "agt-000001", "2026-Q4")
	if !ok || got.Band != BandA {
		t.Fatalf("assessment rehydrate: %+v ok=%v", got, ok)
	}
	// Restored assessment blocks re-assessment (WORM).
	e.LoadAgent(Agent{ID: "agt-000001", TenantID: "t1", CommissionBps: 100, AccreditedAt: now})
	if _, err := e.AssessKPI("t1", "agt-000001", "2026-Q4", money.NGN(1), now); err != ErrKPIAssessed {
		t.Fatalf("restored assessment must block re-pay: %v", err)
	}
	a2 := e.Accredit("t1", "New", "0", "KD", 100, now)
	if a2.ID == "aga-000090" || a2.ID == "agk-000091" {
		t.Fatalf("ID collision after rehydrate: %s", a2.ID)
	}
}

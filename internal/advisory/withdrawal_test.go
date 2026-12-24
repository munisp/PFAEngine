package advisory

import (
	"testing"

	"github.com/munisp/pfaengine/internal/money"
)

func TestSimulateWithdrawalDeterministic(t *testing.T) {
	args := func() (money.Kobo, money.Kobo, int, int, int64, int64, int) {
		return money.NGN(5000000), money.NGN(35000), 15, 35,
			DefaultRealReturnBps, DefaultInflationBps, LifeExpectancyAge
	}
	a, err := SimulateWithdrawal(args())
	if err != nil {
		t.Fatal(err)
	}
	b, err := SimulateWithdrawal(args())
	if err != nil {
		t.Fatal(err)
	}
	if a.SustainableMonthly != b.SustainableMonthly || a.DepletionAge != b.DepletionAge ||
		len(a.Projection) != len(b.Projection) {
		t.Fatalf("non-deterministic: %+v vs %+v", a, b)
	}
	for i := range a.Projection {
		if a.Projection[i] != b.Projection[i] {
			t.Fatalf("row %d differs: %+v vs %+v", i, a.Projection[i], b.Projection[i])
		}
	}
}

func TestSimulateWithdrawalShape(t *testing.T) {
	w, err := SimulateWithdrawal(money.NGN(5000000), money.NGN(35000), 15, 35,
		DefaultRealReturnBps, DefaultInflationBps, LifeExpectancyAge)
	if err != nil {
		t.Fatal(err)
	}
	// Retirement at 50; horizon = 75−50 = 25 years.
	if w.Assumptions.LifeExpectancyYears != 25 {
		t.Fatalf("horizon = %d, want 25", w.Assumptions.LifeExpectancyYears)
	}
	if w.Assumptions.RealReturnBps != 200 || w.Assumptions.InflationBps != 1500 {
		t.Fatalf("assumptions = %+v", w.Assumptions)
	}
	if len(w.Projection) != 15+25 {
		t.Fatalf("rows = %d, want 40", len(w.Projection))
	}
	// Accumulation rows have no draw and grow.
	if w.Projection[0].AnnualDraw != 0 || w.Projection[0].Age != 36 || w.Projection[0].Year != 1 {
		t.Fatalf("first row = %+v", w.Projection[0])
	}
	pot := w.Projection[14].Balance
	if pot <= money.NGN(5000000) {
		t.Fatalf("pot = %s did not grow", pot.Naira())
	}
	if w.Projection[14].Age != 50 {
		t.Fatalf("retirement row age = %d, want 50", w.Projection[14].Age)
	}
	// Sustainable draw is positive and never depletes before the horizon.
	if w.SustainableMonthly <= 0 {
		t.Fatal("sustainable monthly should be positive")
	}
	for _, row := range w.Projection[15:] {
		if row.AnnualDraw <= 0 {
			t.Fatalf("drawdown row missing draw: %+v", row)
		}
		if row.Balance < 0 {
			t.Fatalf("balance went negative: %+v", row)
		}
	}
	// Depletion at (or after) the life-expectancy horizon for a sustainable draw.
	if w.DepletionAge < 75 {
		t.Fatalf("depletion age = %d, want >= 75", w.DepletionAge)
	}
	// Inflation indexation: later draws are larger than earlier draws.
	first, last := w.Projection[15].AnnualDraw, w.Projection[len(w.Projection)-1].AnnualDraw
	if last <= first {
		t.Fatalf("draw not inflation-indexed: first=%s last=%s", first.Naira(), last.Naira())
	}
}

func TestSimulateWithdrawalSustainabilityIsMaximal(t *testing.T) {
	pot := money.NGN(10000000)
	w, err := SimulateWithdrawal(pot, 0, 10, 40,
		DefaultRealReturnBps, DefaultInflationBps, LifeExpectancyAge)
	if err != nil {
		t.Fatal(err)
	}
	nom := nominalBps(DefaultRealReturnBps, DefaultInflationBps)
	retiredPot := w.Projection[9].Balance
	// SustainableMonthly is the floored monthly draw; the true maximal
	// annual draw D satisfies monthly*12 ≤ D < monthly*12+12.
	draw := w.SustainableMonthly * 12
	if !survives(retiredPot, draw, w.Assumptions.LifeExpectancyYears, nom, DefaultInflationBps) {
		t.Fatal("sustainable draw does not survive")
	}
	if survives(retiredPot, draw+12, w.Assumptions.LifeExpectancyYears, nom, DefaultInflationBps) {
		t.Fatal("draw is not maximal (within the monthly rounding band)")
	}
}

func TestSimulateWithdrawalEmptyPot(t *testing.T) {
	w, err := SimulateWithdrawal(0, 0, 10, 40,
		DefaultRealReturnBps, DefaultInflationBps, LifeExpectancyAge)
	if err != nil {
		t.Fatal(err)
	}
	if w.SustainableMonthly != 0 {
		t.Fatalf("sustainable = %d, want 0", w.SustainableMonthly)
	}
	if w.DepletionAge != 50 {
		t.Fatalf("depletion age = %d, want 50 (retirement)", w.DepletionAge)
	}
}

func TestSimulateWithdrawalValidation(t *testing.T) {
	if _, err := SimulateWithdrawal(0, 0, 0, 40, 200, 1500, 75); err != ErrBadHorizon {
		t.Fatalf("err = %v, want ErrBadHorizon", err)
	}
	if _, err := SimulateWithdrawal(0, 0, 10, 0, 200, 1500, 75); err != ErrBadAge {
		t.Fatalf("err = %v, want ErrBadAge", err)
	}
	if _, err := SimulateWithdrawal(0, 0, 10, 40, 200, -1, 75); err != ErrBadInflation {
		t.Fatalf("err = %v, want ErrBadInflation", err)
	}
	if _, err := SimulateWithdrawal(0, 0, 10, 40, 0, 1500, 75); err != ErrBadRate {
		t.Fatalf("err = %v, want ErrBadRate", err)
	}
}

func TestNominalBpsExactComposition(t *testing.T) {
	// (1.02)(1.15)−1 = 0.173 → 1730 bps.
	if got := nominalBps(200, 1500); got != 1730 {
		t.Fatalf("nominalBps = %d, want 1730", got)
	}
	if got := nominalBps(0, 0); got != 0 {
		t.Fatalf("nominalBps = %d, want 0", got)
	}
}

func TestHorizonFloor(t *testing.T) {
	// Member already past the life-expectancy anchor: horizon floors at 1.
	w, err := SimulateWithdrawal(money.NGN(1000000), 0, 1, 79,
		DefaultRealReturnBps, DefaultInflationBps, LifeExpectancyAge)
	if err != nil {
		t.Fatal(err)
	}
	if w.Assumptions.LifeExpectancyYears != 1 {
		t.Fatalf("horizon = %d, want 1", w.Assumptions.LifeExpectancyYears)
	}
}

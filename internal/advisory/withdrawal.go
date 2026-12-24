package advisory

// withdrawal.go — G8: programmed-withdrawal sustainability simulator.
//
// The simulator answers the member's question "what monthly pension can my
// RSA sustain?" in two phases, all integer kobo (no floats — DA-03):
//
//  1. Accumulation: the current RSA balance plus fixed monthly
//     contributions compound at the NOMINAL annual return until the
//     retirement age (currentAge + yearsToRetire).
//  2. Drawdown (programmed withdrawal, PRA 2014 s.7(1)(a)): from
//     retirement to the life-expectancy horizon the pot earns the nominal
//     return and the member draws an inflation-indexed annual amount
//     (constant REAL terms — preserves purchasing power under naira
//     inflation). The sustainable draw is the maximum first-year annual
//     draw whose balance never goes negative before the horizon, found by
//     binary search on integer kobo; the reported sustainable monthly
//     pension is draw/12.
//
// Documented default assumptions (env-overridable at the HTTP layer):
//
//	real_return_bps:      200 (2%) — conservative long-run real return for
//	                      a PenCom multi-fund RSA (Fund II) net of fees.
//	inflation_bps:       1500 (15%) — Nigerian CPI planning assumption
//	                      (PROJECTION_INFLATION_BPS).
//	life_expectancy_age:   75 years — the drawdown horizon anchor.
//	                      internal/benefit's programmed-withdrawal rules
//	                      (ProgrammedWithdrawalSchedule) accept an external
//	                      term and ship no mortality table, so this is a
//	                      documented constant (PenCom's programmed
//	                      withdrawal template spans ~25 years post age 50).
//	                      Override via PROJECTION_LIFE_EXPECTANCY_AGE.
//
// Nominal return composition is exact: nominal = (1+real)(1+infl)−1, in
// basis points computed as real + infl + real*infl/10000. The simulation
// is fully deterministic: identical inputs always produce identical kobo.

import (
	"errors"

	"github.com/munisp/pfaengine/internal/money"
)

// Documented default assumptions (see file header).
const (
	DefaultRealReturnBps int64 = 200  // 2% real
	DefaultInflationBps  int64 = 1500 // 15% CPI planning assumption
	LifeExpectancyAge          = 75   // drawdown horizon anchor (years)
)

var (
	ErrBadAge       = errors.New("advisory: current age must be in (0, 120)")
	ErrBadInflation = errors.New("advisory: inflation must be in [0, 10000] bps")
)

// WithdrawalAssumptions are the assumptions echoed to the member.
type WithdrawalAssumptions struct {
	RealReturnBps int64 `json:"real_return_bps"`
	InflationBps  int64 `json:"inflation_bps"`
	// LifeExpectancyYears is the programmed-withdrawal drawdown horizon:
	// the number of post-retirement years the money must last
	// (LifeExpectancyAge − retirement age, minimum 1).
	LifeExpectancyYears int `json:"life_expectancy_years"`
}

// WithdrawalYear is one projection row (year offset from "now").
type WithdrawalYear struct {
	Year       int        `json:"year"` // 1-based offset from today
	Age        int        `json:"age"`
	Balance    money.Kobo `json:"balance_kobo"`     // year-end balance after growth and draw
	AnnualDraw money.Kobo `json:"annual_draw_kobo"` // 0 during accumulation
}

// Withdrawal is the full programmed-withdrawal sustainability result.
type Withdrawal struct {
	SustainableMonthly money.Kobo            `json:"sustainable_monthly_kobo"`
	DepletionAge       int                   `json:"depletion_age"`
	Assumptions        WithdrawalAssumptions `json:"assumptions"`
	Projection         []WithdrawalYear      `json:"projection"`
}

// nominalBps composes the exact nominal annual return from a real return
// and inflation: (1+r)(1+i)−1 in basis points, integer math.
func nominalBps(realBps, inflBps int64) int64 {
	return realBps + inflBps + realBps*inflBps/10000
}

// drawdownYear applies one year of growth then the year's draw:
//
//	balance = balance + balance*nominalBps/10000 − draw
func drawdownYear(balance, draw money.Kobo, nomBps int64) money.Kobo {
	b := int64(balance)
	b = b + b*nomBps/10000 - int64(draw)
	return money.Kobo(b)
}

// escalate inflates a draw one year: draw × (1+infl), integer math.
func escalate(draw money.Kobo, inflBps int64) money.Kobo {
	d := int64(draw)
	return money.Kobo(d + d*inflBps/10000)
}

// survives reports whether the pot sustains the inflation-indexed draw
// schedule (first-year draw d, escalating at inflBps) for horizon years
// without the year-end balance ever going negative.
func survives(pot, d money.Kobo, horizon int, nomBps, inflBps int64) bool {
	b := pot
	draw := d
	for y := 0; y < horizon; y++ {
		b = drawdownYear(b, draw, nomBps)
		if b < 0 {
			return false
		}
		draw = escalate(draw, inflBps)
	}
	return true
}

// SimulateWithdrawal computes the sustainable programmed-withdrawal
// pension for a member of currentAge with the given RSA balance and fixed
// monthly contribution, retiring in yearsToRetire years. lifeExpAge is
// the life-expectancy horizon anchor (pass LifeExpectancyAge for the
// documented default). Deterministic: same inputs → same output.
func SimulateWithdrawal(balance, monthlyContrib money.Kobo, yearsToRetire, currentAge int,
	realBps, inflBps int64, lifeExpAge int) (Withdrawal, error) {
	if yearsToRetire <= 0 {
		return Withdrawal{}, ErrBadHorizon
	}
	if currentAge <= 0 || currentAge >= 120 {
		return Withdrawal{}, ErrBadAge
	}
	if inflBps < 0 || inflBps > 10000 {
		return Withdrawal{}, ErrBadInflation
	}
	if realBps <= 0 || realBps > 10000 {
		return Withdrawal{}, ErrBadRate
	}
	retireAge := currentAge + yearsToRetire
	horizon := lifeExpAge - retireAge
	if horizon < 1 {
		horizon = 1
	}
	nom := nominalBps(realBps, inflBps)

	// Phase 1 — accumulation rows (one per year, compounded monthly).
	w := Withdrawal{
		Assumptions: WithdrawalAssumptions{
			RealReturnBps:       realBps,
			InflationBps:        inflBps,
			LifeExpectancyYears: horizon,
		},
	}
	b := balance
	for y := 1; y <= yearsToRetire; y++ {
		b = compound(b, monthlyContrib, 12, nom)
		w.Projection = append(w.Projection, WithdrawalYear{
			Year: y, Age: currentAge + y, Balance: b,
		})
	}
	pot := b

	// Phase 2 — sustainable first-year annual draw via binary search on
	// integer kobo. The draw escalates with inflation each year so the
	// member's REAL pension is level.
	var draw money.Kobo
	if pot > 0 {
		lo, hi := money.Kobo(0), pot // a draw of the whole pot in year 1 never survives horizon ≥ 1 with positive growth… it may; hi is inclusive-safe below
		// Invariant: survives(lo) is always true (draw 0 survives);
		// search the max surviving draw in [lo, hi].
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if survives(pot, mid, horizon, nom, inflBps) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		draw = lo
	}
	w.SustainableMonthly = draw / 12

	// Drawdown rows + depletion age: the sustainable draw exhausts the pot
	// at the life-expectancy horizon by construction; if the pot is empty
	// the balance depletes immediately at retirement.
	b = pot
	depleted := false
	w.DepletionAge = retireAge + horizon
	if pot <= 0 {
		w.DepletionAge = retireAge
		depleted = true
	}
	d := draw
	for t := 1; t <= horizon; t++ {
		b = drawdownYear(b, d, nom)
		w.Projection = append(w.Projection, WithdrawalYear{
			Year: yearsToRetire + t, Age: retireAge + t, Balance: b, AnnualDraw: d,
		})
		if !depleted && b <= 0 {
			w.DepletionAge = retireAge + t
			depleted = true
		}
		d = escalate(d, inflBps)
	}
	return w, nil
}

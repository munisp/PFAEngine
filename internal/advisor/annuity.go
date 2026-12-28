package advisor

// annuity.go — documented annuity-certain fallback for the retirement
// projection when the member's age is NOT known (so the platform's
// programmed-withdrawal simulator internal/advisory cannot run).
//
// Method (deterministic, integer kobo, no floats):
//
//  1. Accumulation: the current RSA balance compounds annually at
//     annuityGrowthBps (5% nominal — deliberately conservative against
//     the simulator's ~17% nominal, since this estimate carries no
//     inflation-indexed drawdown protection and must not overstate).
//     Monthly contributions are credited mid-year (half-year growth —
//     the standard annuity-due/immediate midpoint approximation).
//  2. Payout: the pot is divided evenly over annuityPayoutYears (15)
//     years of monthly payments with NO growth during payout — a
//     level annuity-certain, again conservative.
//
// This is an ESTIMATE for guidance only; the reply template says so. It
// is replaced by the programmed-withdrawal simulator whenever the
// member's age is on file.

import "github.com/munisp/pfaengine/internal/money"

const (
	annuityGrowthBps   int64 = 500 // 5% nominal annual growth
	annuityPayoutYears int64 = 15  // level payout horizon
)

// annuityCertain returns (pot at retirement, level monthly pension).
func annuityCertain(balance, monthly money.Kobo, years int) (pot, pension money.Kobo) {
	pot = balance
	for y := 0; y < years; y++ {
		// pot*(1+g) + 12*monthly*(1+g/2) — mid-year contribution credit.
		pot = money.Kobo(int64(pot)*(10000+annuityGrowthBps)/10000 +
			int64(monthly)*12*(10000+annuityGrowthBps/2)/10000)
	}
	months := annuityPayoutYears * 12
	if months <= 0 {
		return pot, 0
	}
	return pot, pot / money.Kobo(months)
}

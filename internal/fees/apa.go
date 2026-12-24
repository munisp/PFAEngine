package fees

import "github.com/munisp/pfaengine/internal/money"

// apa.go implements the fee side of the PenCom Accredited Pension Agent
// (APA) fee circular (September 2025): agent remuneration is
// KPI-conditioned and carries an annuitized performance bonus of UP TO
// 40% of the management-based fees earned on the contributions the agent
// mobilised. The management fees themselves accrue through the same
// asset-based machinery as every other fee (AccrueDaily on the mobilised
// AUM at the fund's annual bps rate) — this file only adds the capped
// bonus accrual. All integer kobo, never floats (DA-03).

// MaxAPABonusPct is the circular's hard cap on the annuitized APA
// performance bonus: 40% of management-based fees on mobilised
// contributions.
const MaxAPABonusPct = 40

// APABonusAccrual computes the annuitized performance-bonus accrual on the
// management-based fees earned on an APA's mobilised contributions for one
// KPI measurement period: managementFees x min(pct, 40) / 100. The
// percentage is clamped into [0, MaxAPABonusPct] so no caller can accrue
// above the circular's cap even by mistake. Uses the integer rational
// multiply (round half away from zero) shared by every fee computation.
func APABonusAccrual(managementFees money.Kobo, pct int64) money.Kobo {
	if pct < 0 {
		pct = 0
	}
	if pct > MaxAPABonusPct {
		pct = MaxAPABonusPct
	}
	return money.MulKobo(managementFees, pct, 100)
}

// APAManagementFeesDaily accrues one day of management-based fees on the
// portion of fund AUM an agent mobilised. It is the plain asset-based
// accrual (AccrueDaily) — the APA bonus is a capped share of the total of
// these daily accruals over the KPI measurement period. A named alias
// exists so call sites read as the circular intends.
func APAManagementFeesDaily(mobilisedNAV money.Kobo, annualBps int64) money.Kobo {
	return AccrueDaily(mobilisedNAV, annualBps)
}

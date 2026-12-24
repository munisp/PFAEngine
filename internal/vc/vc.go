// Package vc implements FR-505 / BR-18: Voluntary Contributions (VC).
//
// Regulatory position after the PenCom PPP Guidelines (September 2025):
// ALL Voluntary Contributions are deemed part of the Personal Pension
// Plan (PPP). This package therefore reconciles the retired Jun-2024 VC
// regime with the PPP regime:
//
//   - LEGACY VC — lodgments made BEFORE PPPEffective (2025-09-01) keep
//     their grandfathered Jun-2024 rights: the contingent half is
//     withdrawable from 1 year after account opening, and income is
//     taxable if withdrawn within 5 years (see TaxableIncome).
//   - PPP-DEEMED VC — lodgments made ON OR AFTER PPPEffective are PPP
//     sub-balances: they follow the PPP rules in internal/micropension
//     (same 50/50 split; contingent access from SeasoningMonths = 3
//     months after account opening). DeemedBalances exposes the mapping:
//     VC contingent -> PPP contingent, VC fixed -> PPP retirement.
//
// Both engines use identical integer kobo math (50% contingent,
// remainder to retirement/fixed) so a member holding both VC and PPP
// money gets consistent answers from either engine.
//
// Single lodgments of ₦5,000,000 or more remain reportable to the EFCC.
// Integer kobo throughout.
package vc

import (
	"errors"
	"time"

	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
)

var (
	ErrInsufficient = errors.New("vc: amount exceeds contingent balance")
	// ErrAccessLock covers both access regimes: legacy VC contingent is
	// locked for AccessLockYears from opening; PPP-deemed contingent is
	// locked for micropension.SeasoningMonths from opening.
	ErrAccessLock  = errors.New("vc: contingent locked (legacy: 1 year from opening; PPP-deemed: 3 months from opening)")
	ErrNonPositive = errors.New("vc: amount must be positive")
)

// PPPEffective is the cutover date for the VC->PPP deeming (PPP
// Guidelines, September 2025). Lodgments before this date keep the
// grandfathered Jun-2024 VC treatment; lodgments on/after it are PPP
// sub-balances. Ops must confirm the exact commencement date against the
// gazetted circular before go-live.
var PPPEffective = micropension.PPPEffective

// AccessLockYears is the minimum holding period before contingent access
// for LEGACY (pre-PPP) VC deposits only.
const AccessLockYears = 1

// TaxFreeHoldYears: income on LEGACY VC withdrawn before this many years
// is taxable (Jun-2024 VC Guidelines; grandfathered for pre-PPP deposits).
const TaxFreeHoldYears = 5

// EFCCReportKobo is the single-lodgment EFCC reporting threshold (₦5m).
const EFCCReportKobo = money.Kobo(500_000_000)

// Lodgment is one contribution into the VC account.
type Lodgment struct {
	Amount money.Kobo `json:"amount_kobo"`
	At     time.Time  `json:"at"`
}

// IsLegacy reports whether the lodgment predates the PPP deeming and
// therefore keeps the grandfathered Jun-2024 VC withdrawal/tax rights.
func (l Lodgment) IsLegacy() bool { return l.At.Before(PPPEffective) }

// Account is a voluntary-contribution balance pair with an audit ledger.
// ContingentWithdrawn was added for the PPP deeming (omitempty, so
// pre-existing snapshots decode unchanged) and is used to attribute
// withdrawals across the legacy / PPP-deemed sub-balances.
type Account struct {
	Contingent          money.Kobo `json:"contingent_kobo"`
	Fixed               money.Kobo `json:"fixed_kobo"`
	OpenedAt            time.Time  `json:"opened_at"`
	Ledger              []Lodgment `json:"ledger,omitempty"`
	ContingentWithdrawn money.Kobo `json:"contingent_withdrawn_kobo,omitempty"`
}

// NewAccount opens a VC account.
func NewAccount(openedAt time.Time) *Account { return &Account{OpenedAt: openedAt} }

// Contribute splits amount 50% contingent / 50% fixed; the integer
// remainder goes to fixed (the same 50/50 kobo math the PPP engine
// applies, so both engines agree). The lodgment is appended to the
// ledger; lodgments on/after PPPEffective are deemed PPP sub-balances.
func (a *Account) Contribute(amount money.Kobo, at time.Time) {
	c := money.Kobo(int64(amount) * micropension.ContingentPct / 100) // truncated; remainder to fixed
	a.Contingent += c
	a.Fixed += amount - c
	a.Ledger = append(a.Ledger, Lodgment{Amount: amount, At: at})
}

// DeemedBalances is the VC->PPP reconciliation view (PPP Guidelines,
// Sep 2025): it attributes the pooled balances across the grandfathered
// legacy regime and the PPP-deemed regime.
//
//	VC contingent -> PPP contingent sub-balance (PPPContingent)
//	VC fixed      -> PPP retirement sub-balance (PPPRetirement)
//
// Contingent withdrawals are attributed legacy-first (grandfathered
// rights are consumed before PPP-deemed rights), which is deterministic
// and maximally preserves the member's documented legacy position.
// Accounts with no ledger (persisted before the ledger existed) treat
// their entire balance as legacy.
type DeemedBalances struct {
	LegacyContingent money.Kobo `json:"legacy_contingent_kobo"`
	LegacyFixed      money.Kobo `json:"legacy_fixed_kobo"`
	PPPContingent    money.Kobo `json:"ppp_contingent_kobo"`
	PPPRetirement    money.Kobo `json:"ppp_retirement_kobo"`
}

// DeemedBalances computes the legacy / PPP-deemed split of the account.
func (a *Account) DeemedBalances() DeemedBalances {
	var d DeemedBalances
	if len(a.Ledger) == 0 {
		// Pre-ledger persisted data: grandfather everything.
		d.LegacyContingent, d.LegacyFixed = a.Contingent, a.Fixed
		return d
	}
	for _, l := range a.Ledger {
		c := money.Kobo(int64(l.Amount) * micropension.ContingentPct / 100)
		if l.IsLegacy() {
			d.LegacyContingent += c
			d.LegacyFixed += l.Amount - c
		} else {
			d.PPPContingent += c
			d.PPPRetirement += l.Amount - c
		}
	}
	// Attribute withdrawals legacy-first.
	w := a.ContingentWithdrawn
	if w > d.LegacyContingent {
		d.PPPContingent -= w - d.LegacyContingent
		d.LegacyContingent = 0
	} else {
		d.LegacyContingent -= w
	}
	return d
}

// WithdrawContingent pays amount out of the contingent balance only.
// Access is governed per sub-balance:
//
//   - legacy contingent: accessible from AccessLockYears (1 year) after
//     account opening (grandfathered Jun-2024 rule);
//   - PPP-deemed contingent: accessible from micropension.SeasoningMonths
//     (3 months) after account opening (PPP Guidelines, Sep 2025).
//
// Note: the PPP 7-day contingent cadence is enforced by the PPP engine
// (internal/micropension) for PPP accounts; the VC engine does not track
// a cadence for deemed balances.
func (a *Account) WithdrawContingent(amount money.Kobo, at time.Time) error {
	if amount <= 0 {
		return ErrNonPositive
	}
	if amount > a.Contingent {
		return ErrInsufficient
	}
	d := a.DeemedBalances()
	var avail money.Kobo
	if !at.Before(a.OpenedAt.AddDate(AccessLockYears, 0, 0)) {
		avail += d.LegacyContingent
	}
	if !at.Before(a.OpenedAt.AddDate(0, micropension.SeasoningMonths, 0)) {
		avail += d.PPPContingent
	}
	if amount > avail {
		return ErrAccessLock
	}
	a.Contingent -= amount
	a.ContingentWithdrawn += amount
	return nil
}

// TaxableIncome returns the taxable portion of LEGACY VC income: the
// full income if withdrawn before TaxFreeHoldYears, zero otherwise. This
// grandfathered Jun-2024 rule applies only to income on pre-PPP VC
// deposits; income on PPP-deemed deposits follows the PPP tax treatment
// (retirement-account income, taxed per PRA 2014 at benefit).
func TaxableIncome(income money.Kobo, heldYears int) money.Kobo {
	if heldYears < TaxFreeHoldYears {
		return income
	}
	return 0
}

// EFCCReportable reports whether a single lodgment meets the ₦5,000,000
// EFCC reporting threshold.
func EFCCReportable(amount money.Kobo) bool {
	return amount >= EFCCReportKobo
}

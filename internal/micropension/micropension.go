// Package micropension implements FR-504 / BR-17: the Personal Pension
// Plan (PPP) account, successor to the retired Micro Pension Plan (MPP),
// per the PenCom PPP Guidelines of September 2025:
//
//   - Each contribution splits 50% contingent / 50% retirement (integer
//     split, remainder to retirement). This supersedes the retired MPP
//     40% contingent / 60% retirement split.
//   - The contingent portion is first accessible 3 months after ACCOUNT
//     OPENING — the Sep-2025 guidelines anchor seasoning to account
//     opening, not the first contribution — and thereafter at most once
//     every 7 days.
//   - Formal-sector employees may make supplementary PPP contributions,
//     either directly or via their employer with written authorization
//     (see ContributeSupplementary).
//   - The PPP account auto-converts to the formal Contributory Pension
//     Scheme (CPS) after 1 month of formal-sector remittances (see
//     RecordFormalRemittance / DueForCPSConversion / ConvertToCPS).
//
// All existing Voluntary Contributions are deemed part of the PPP; the
// reconciliation and grandfathering of pre-existing VC rights live in
// internal/vc. All amounts are integer kobo.
package micropension

import (
	"errors"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

var (
	ErrInsufficient      = errors.New("micropension: amount exceeds contingent balance")
	ErrSeasoning         = errors.New("micropension: contingent access only 3 months after account opening")
	ErrWithdrawalCadence = errors.New("micropension: contingent withdrawals at most once every 7 days")
	ErrNonPositive       = errors.New("micropension: amount must be positive")
	// ErrConverted rejects new contributions after the account has been
	// converted to the CPS.
	ErrConverted = errors.New("micropension: account already converted to CPS")
	// ErrConversionNotDue: fewer than CPSConversionMonths of formal-sector
	// remittances have elapsed.
	ErrConversionNotDue = errors.New("micropension: CPS conversion requires 1 month of formal-sector remittances")
	// ErrEmployerAuthorization: an employer-remitted supplementary PPP
	// contribution requires the member's written authorization.
	ErrEmployerAuthorization = errors.New("micropension: employer-remitted supplementary contribution requires member authorization")
)

const (
	// ContingentPct / RetirementPct are the PPP split per the Sep-2025
	// PPP Guidelines (was 40/60 under the retired MPP).
	ContingentPct = 50
	RetirementPct = 100 - ContingentPct

	// SeasoningMonths is the wait after account OPENING before the first
	// contingent withdrawal (PPP Guidelines, Sep 2025).
	SeasoningMonths = 3

	// CPSConversionMonths of formal-sector remittances trigger automatic
	// conversion of the PPP account to the formal CPS (PPP Guidelines,
	// Sep 2025).
	CPSConversionMonths = 1
)

// WithdrawalCadence is the minimum gap between contingent withdrawals.
const WithdrawalCadence = 7 * 24 * time.Hour

// PPPEffective is the PPP commencement date used across the platform
// (PPP Guidelines, September 2025). Ops must confirm the exact
// commencement date against the gazetted circular before go-live.
var PPPEffective = time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC)

// ContributionSource flags where a PPP contribution originated.
type ContributionSource string

const (
	// SourceInformal is the member's own contribution (informal sector /
	// self-employed) — the default for Contribute.
	SourceInformal ContributionSource = "informal"
	// SourceFormalDirect is a supplementary PPP contribution paid directly
	// by a formal-sector employee.
	SourceFormalDirect ContributionSource = "formal_direct"
	// SourceFormalEmployer is a supplementary PPP contribution remitted
	// via the member's employer (requires written authorization).
	SourceFormalEmployer ContributionSource = "formal_employer"
)

// Contribution is one contribution into the PPP account, with its source.
type Contribution struct {
	Amount money.Kobo         `json:"amount_kobo"`
	At     time.Time          `json:"at"`
	Source ContributionSource `json:"source,omitempty"`
}

// Account is a PPP balance pair with seasoning timestamps and CPS
// conversion state. All fields carry JSON tags so the account survives
// snapshot persistence; fields added for the Sep-2025 rules are
// omitempty so pre-existing snapshots decode unchanged (a zero OpenedAt
// falls back to FirstContribution as the seasoning anchor).
type Account struct {
	Contingent               money.Kobo     `json:"contingent_kobo"`
	Retirement               money.Kobo     `json:"retirement_kobo"`
	OpenedAt                 time.Time      `json:"opened_at,omitempty"`
	FirstContribution        time.Time      `json:"first_contribution"`
	LastContingentWithdrawal time.Time      `json:"last_contingent_withdrawal,omitempty"`
	Ledger                   []Contribution `json:"ledger,omitempty"`

	// FormalRemittanceSince is when the first formal-sector (CPS)
	// remittance for this member was observed; drives auto-conversion.
	FormalRemittanceSince time.Time `json:"formal_remittance_since,omitempty"`
	ConvertedToCPS        bool      `json:"converted_to_cps,omitempty"`
	ConvertedAt           time.Time `json:"converted_at,omitempty"`
}

// Open opens a PPP account; the contingent-access seasoning clock starts
// at openedAt (PPP Guidelines, Sep 2025: 3 months after account opening).
func Open(openedAt time.Time) *Account { return &Account{OpenedAt: openedAt} }

// Contribute splits amount ContingentPct% contingent / RetirementPct%
// retirement; the integer remainder goes to retirement. The source is
// recorded as SourceInformal (the member's own PPP contribution).
//
// For legacy zero-value accounts (no OpenedAt), the first contribution
// backfills OpenedAt so the Sep-2025 anchor is well defined; new callers
// should construct accounts with Open.
func (a *Account) Contribute(amount money.Kobo, at time.Time) {
	a.contribute(amount, at, SourceInformal)
}

// ContributeSupplementary records a supplementary PPP contribution from a
// formal-sector employee (PPP Guidelines, Sep 2025). source must be
// SourceFormalDirect or SourceFormalEmployer; employer-remitted
// contributions additionally require employerAuthorized (the member's
// written authorization). Withdrawal rules are unchanged: the money
// splits 50/50 like any other PPP contribution.
func (a *Account) ContributeSupplementary(amount money.Kobo, at time.Time, source ContributionSource, employerAuthorized bool) error {
	switch source {
	case SourceFormalDirect:
		// no employer involvement; authorization not required
	case SourceFormalEmployer:
		if !employerAuthorized {
			return ErrEmployerAuthorization
		}
	default:
		return errors.New("micropension: supplementary contribution source must be formal_direct or formal_employer")
	}
	if amount <= 0 {
		return ErrNonPositive
	}
	if a.ConvertedToCPS {
		return ErrConverted
	}
	a.contribute(amount, at, source)
	return nil
}

func (a *Account) contribute(amount money.Kobo, at time.Time, source ContributionSource) {
	c := money.Kobo(int64(amount) * ContingentPct / 100) // truncated; remainder to retirement
	a.Contingent += c
	a.Retirement += amount - c
	if a.OpenedAt.IsZero() {
		a.OpenedAt = at // legacy backfill; new accounts use Open
	}
	if a.FirstContribution.IsZero() {
		a.FirstContribution = at
	}
	a.Ledger = append(a.Ledger, Contribution{Amount: amount, At: at, Source: source})
}

// seasoningAnchor is the Sep-2025 anchor for contingent access: account
// opening. Accounts persisted before OpenedAt existed fall back to the
// first contribution date.
func (a *Account) seasoningAnchor() time.Time {
	if !a.OpenedAt.IsZero() {
		return a.OpenedAt
	}
	return a.FirstContribution
}

// WithdrawContingent pays amount out of the contingent balance. The first
// withdrawal requires SeasoningMonths since the account was opened;
// subsequent withdrawals require WithdrawalCadence since the last one.
// The retirement balance is never touchable here.
func (a *Account) WithdrawContingent(amount money.Kobo, at time.Time) error {
	if amount <= 0 {
		return ErrNonPositive
	}
	if amount > a.Contingent {
		return ErrInsufficient
	}
	if a.LastContingentWithdrawal.IsZero() {
		anchor := a.seasoningAnchor()
		if anchor.IsZero() || at.Before(anchor.AddDate(0, SeasoningMonths, 0)) {
			return ErrSeasoning
		}
	} else if at.Before(a.LastContingentWithdrawal.Add(WithdrawalCadence)) {
		return ErrWithdrawalCadence
	}
	a.Contingent -= amount
	a.LastContingentWithdrawal = at
	return nil
}

// RecordFormalRemittance notes that a formal-sector (CPS) employer
// contribution schedule has remitted for this member. It is the trigger
// point for auto-conversion: invoke it from the CPS contribution posting
// path (or a periodic reconciliation job) whenever an employer remittance
// hits a member who still holds a PPP account. Idempotent: only the
// first remittance starts the CPSConversionMonths clock, and calls after
// conversion are no-ops.
func (a *Account) RecordFormalRemittance(at time.Time) {
	if a.ConvertedToCPS {
		return
	}
	if a.FormalRemittanceSince.IsZero() || at.Before(a.FormalRemittanceSince) {
		a.FormalRemittanceSince = at
	}
}

// DueForCPSConversion reports whether the account has seen at least
// CPSConversionMonths of formal-sector remittances and is therefore due
// for automatic conversion to the CPS (PPP Guidelines, Sep 2025).
func (a *Account) DueForCPSConversion(at time.Time) bool {
	if a.ConvertedToCPS || a.FormalRemittanceSince.IsZero() {
		return false
	}
	return !at.Before(a.FormalRemittanceSince.AddDate(0, CPSConversionMonths, 0))
}

// CPSConversion is the result of converting a PPP account to the formal
// CPS: the balances to credit into the member's CPS RSA, and when.
type CPSConversion struct {
	Contingent  money.Kobo `json:"contingent_kobo"`
	Retirement  money.Kobo `json:"retirement_kobo"`
	ConvertedAt time.Time  `json:"converted_at"`
}

// ConvertToCPS converts the PPP account to the CPS once
// CPSConversionMonths of formal-sector remittances have elapsed. The
// balances are zeroed here and returned so the caller can credit the
// member's CPS RSA in the same posting. Idempotent: repeat calls after
// conversion return converted=false with no error and mutate nothing.
// State is durable-compatible (ConvertedToCPS/ConvertedAt persist via the
// account snapshot).
func (a *Account) ConvertToCPS(at time.Time) (CPSConversion, bool, error) {
	if a.ConvertedToCPS {
		return CPSConversion{}, false, nil
	}
	if !a.DueForCPSConversion(at) {
		return CPSConversion{}, false, ErrConversionNotDue
	}
	conv := CPSConversion{Contingent: a.Contingent, Retirement: a.Retirement, ConvertedAt: at}
	a.Contingent, a.Retirement = 0, 0
	a.ConvertedToCPS, a.ConvertedAt = true, at
	return conv, true, nil
}

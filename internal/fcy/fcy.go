// Package fcy implements FR-508 / BR-22: the foreign-currency (Fund VII)
// USD RSA. Amounts are integer US cents (DA-03 analog — never floats) via
// the local Cents type. Per the PenCom Foreign Currency Pension
// Contributions Guidelines (Sep 2025) contributions split 60% CONTINGENT /
// 40% RETIREMENT (integer split, remainder to retirement). Withdrawals
// require a 6-month minimum holding period from account opening and are
// capped at 2 per rolling year across BOTH sub-balances; retirement
// sub-balance withdrawals additionally require a recorded 1-month
// pre-retirement notice. Contributions strictly above $10,000 are
// reportable to the NFIU. Withdrawals within 5 years of the first
// contribution attract tax on income (rate policy-configurable, see
// internal/regx), which the PFC remits within 21 days — tracked as a
// remittance-due record on the account.
package fcy

import (
	"errors"
	"fmt"
	"time"
)

// Cents is an integer USD minor-unit amount (1 USD = 100 cents).
type Cents int64

var (
	ErrInsufficient     = errors.New("fcy: amount exceeds contingent balance")
	ErrInsufficientRet  = errors.New("fcy: amount exceeds retirement balance")
	ErrSeasoning        = errors.New("fcy: withdrawals only 6 months after account opening")
	ErrWithdrawalCap    = errors.New("fcy: maximum 2 withdrawals per rolling year")
	ErrNonPositive      = errors.New("fcy: amount must be positive")
	ErrSourceMismatch   = errors.New("fcy: contribution source does not match the account's bound source account")
	ErrBadSource        = errors.New("fcy: source_type must be NRNOA or DOMICILIARY with a source_ref")
	ErrRetirementNotice = errors.New("fcy: retirement withdrawal requires a recorded 1-month pre-retirement notice")
	ErrNoticeImmature   = errors.New("fcy: pre-retirement notice has not matured (1 month)")
	ErrNoTaxRemittance  = errors.New("fcy: tax remittance not found")
)

// SeasoningMonths is the minimum holding period before ANY withdrawal.
const SeasoningMonths = 6

// MaxWithdrawalsPerYear caps withdrawals per rolling year (shared across
// the contingent and retirement sub-balances).
const MaxWithdrawalsPerYear = 2

// RetirementNoticeMonths is the pre-retirement notice period the member
// must give before drawing on the retirement sub-balance.
const RetirementNoticeMonths = 1

// EarlyWithdrawalYears is the window within which a withdrawal attracts
// tax on income (PenCom FCY Guidelines, Sep 2025).
const EarlyWithdrawalYears = 5

// TaxRemittanceDays is the window within which the PFC must remit the
// early-withdrawal tax.
const TaxRemittanceDays = 21

// NFIUReportCents is the NFIU reporting threshold ($10,000; strictly
// greater amounts are reportable).
const NFIUReportCents = Cents(1_000_000)

// SourceType identifies the regulatory source-account kind that funds an
// FCY account: NRNOA (Non-Resident Nigerian Ordinary Account) for
// diaspora members, or a Domiciliary Account for residents.
type SourceType string

const (
	SourceNRNOA       SourceType = "NRNOA"
	SourceDomiciliary SourceType = "DOMICILIARY"
)

// Source is a bound or candidate source account (type + institution
// reference). The zero Source is unbound.
type Source struct {
	Type SourceType `json:"type"`
	Ref  string     `json:"ref"`
}

// Empty reports whether the source is unset.
func (s Source) Empty() bool { return s.Type == "" && s.Ref == "" }

// Validate enforces the regulatory source-account pair.
func (s Source) Validate() error {
	switch s.Type {
	case SourceNRNOA, SourceDomiciliary:
		if s.Ref == "" {
			return ErrBadSource
		}
		return nil
	default:
		return ErrBadSource
	}
}

// TaxRemittance is the PFC's 21-day remittance-due record for the tax
// assessed on an early withdrawal (within 5 years of the first
// contribution). LedgerRef (Wave 9 withholding) links the record to the
// ledger entry that withheld the tax at payout (the member receives the
// net; the withheld tax sits in fcy-tax-payable:{tenant} until remitted).
type TaxRemittance struct {
	ID           string    `json:"id"`
	WithdrawalAt time.Time `json:"withdrawal_at"`
	BaseCents    Cents     `json:"base_cents"` // withdrawal amount the tax was assessed on
	TaxCents     Cents     `json:"tax_cents"`
	RateMille    int64     `json:"rate_mille"` // permille applied
	DueAt        time.Time `json:"due_at"`     // WithdrawalAt + 21 days
	Remitted     bool      `json:"remitted"`
	RemittedAt   time.Time `json:"remitted_at,omitempty"`
	LedgerRef    string    `json:"ledger_ref,omitempty"` // ledger entry reference of the withholding
}

// Account is a Fund VII USD balance pair with withdrawal tracking,
// source-account binding, the pre-retirement notice and early-withdrawal
// tax remittance records.
type Account struct {
	Retirement          Cents           `json:"retirement_cents"`
	Contingent          Cents           `json:"contingent_cents"`
	OpenedAt            time.Time       `json:"opened_at"`
	WithdrawalsThisYear int             `json:"withdrawals_this_year"`
	YearStart           time.Time       `json:"year_start"`
	TotalWithdrawals    int             `json:"total_withdrawals"`
	SourceType          SourceType      `json:"source_type,omitempty"`
	SourceRef           string          `json:"source_ref,omitempty"`
	FirstContributionAt time.Time       `json:"first_contribution_at,omitempty"`
	RetirementNoticeSet bool            `json:"retirement_notice_set,omitempty"`
	RetirementNoticeAt  time.Time       `json:"retirement_notice_at,omitempty"`
	TaxRemittances      []TaxRemittance `json:"tax_remittances,omitempty"`
}

// NewAccount opens a Fund VII account.
func NewAccount(openedAt time.Time) *Account {
	return &Account{OpenedAt: openedAt, YearStart: openedAt}
}

// Contribute splits amount 60% contingent / 40% retirement (PenCom FCY
// Guidelines, Sep 2025); the integer remainder goes to retirement.
// The first contribution stamps FirstContributionAt (the anchor of the
// 5-year early-withdrawal tax window).
func (a *Account) Contribute(amount Cents, at time.Time) {
	c := Cents(int64(amount) * 60 / 100)
	a.Contingent += c
	a.Retirement += amount - c
	if a.FirstContributionAt.IsZero() {
		a.FirstContributionAt = at
	}
}

// checkSource enforces source-account binding: once the account is bound
// (at open or first contribution), every contribution must carry the
// matching source; a different (or missing) source is rejected. An
// unbound account accepts any source — a carried source then binds it.
func (a *Account) checkSource(src Source) error {
	if a.SourceType == "" {
		return nil
	}
	if src.Type != a.SourceType || src.Ref != a.SourceRef {
		return ErrSourceMismatch
	}
	return nil
}

// bindSource records the source-account binding on an unbound account.
func (a *Account) bindSource(src Source) {
	if a.SourceType == "" && !src.Empty() {
		a.SourceType, a.SourceRef = src.Type, src.Ref
	}
}

// seasoned reports whether the 6-month minimum holding period has elapsed.
func (a *Account) seasoned(at time.Time) bool {
	return !at.Before(a.OpenedAt.AddDate(0, SeasoningMonths, 0))
}

// rollYear resets the rolling-year withdrawal window once a full year has
// elapsed since YearStart.
func (a *Account) rollYear(at time.Time) {
	if !at.Before(a.YearStart.AddDate(1, 0, 0)) {
		a.YearStart = at
		a.WithdrawalsThisYear = 0
	}
}

// earlyWithdrawalTax computes the tax on income due when a withdrawal
// lands inside the 5-year window measured from the first contribution.
// rateMille is policy-configurable (internal/regx) and resolved by the
// caller; a non-positive rate disables the tax.
func (a *Account) earlyWithdrawalTax(amount Cents, at time.Time, rateMille int64) Cents {
	return EarlyWithdrawalTax(*a, amount, at, rateMille)
}

// EarlyWithdrawalTax is the pure (non-mutating) tax computation the ledger
// wiring layer uses to withhold the tax at payout: the same deterministic
// rule the engine applies when the withdrawal commits, so the withholding
// ledger entry (net to the member + tax to fcy-tax-payable:{tenant})
// always reconciles with the recorded TaxRemittance (gross = net + tax).
func EarlyWithdrawalTax(a Account, amount Cents, at time.Time, rateMille int64) Cents {
	if rateMille <= 0 || a.FirstContributionAt.IsZero() {
		return 0
	}
	if !at.Before(a.FirstContributionAt.AddDate(EarlyWithdrawalYears, 0, 0)) {
		return 0
	}
	return Cents(int64(amount) * rateMille / 1000)
}

// recordTax appends the 21-day remittance-due record for an assessed
// early-withdrawal tax and returns it (zero value when no tax was due).
func (a *Account) recordTax(amount, tax Cents, at time.Time, rateMille int64) TaxRemittance {
	if tax <= 0 {
		return TaxRemittance{}
	}
	tr := TaxRemittance{
		ID:           fmt.Sprintf("tax-%d", len(a.TaxRemittances)+1),
		WithdrawalAt: at,
		BaseCents:    amount,
		TaxCents:     tax,
		RateMille:    rateMille,
		DueAt:        at.AddDate(0, 0, TaxRemittanceDays),
	}
	a.TaxRemittances = append(a.TaxRemittances, tr)
	return tr
}

// Withdraw pays amount out of the contingent balance, enforcing the
// 6-month minimum holding period and the 2-per-rolling-year cap. When the
// withdrawal lands inside the 5-year early-withdrawal window it returns
// the assessed tax-on-income and records the PFC's 21-day remittance-due
// obligation on the account.
func (a *Account) Withdraw(amount Cents, at time.Time, earlyTaxRateMille int64) (TaxRemittance, error) {
	if amount <= 0 {
		return TaxRemittance{}, ErrNonPositive
	}
	if amount > a.Contingent {
		return TaxRemittance{}, ErrInsufficient
	}
	if !a.seasoned(at) {
		return TaxRemittance{}, ErrSeasoning
	}
	a.rollYear(at)
	if a.WithdrawalsThisYear >= MaxWithdrawalsPerYear {
		return TaxRemittance{}, ErrWithdrawalCap
	}
	a.Contingent -= amount
	a.WithdrawalsThisYear++
	a.TotalWithdrawals++
	tax := a.earlyWithdrawalTax(amount, at, earlyTaxRateMille)
	return a.recordTax(amount, tax, at, earlyTaxRateMille), nil
}

// RecordRetirementNotice records the member's 1-month pre-retirement
// notice. Recording a new notice refreshes the clock; a retirement
// withdrawal consumes the notice.
func (a *Account) RecordRetirementNotice(at time.Time) {
	a.RetirementNoticeSet = true
	a.RetirementNoticeAt = at
}

// RetirementNoticeMaturesAt returns when the recorded notice matures
// (zero when no notice is recorded).
func (a *Account) RetirementNoticeMaturesAt() time.Time {
	if !a.RetirementNoticeSet {
		return time.Time{}
	}
	return a.RetirementNoticeAt.AddDate(0, RetirementNoticeMonths, 0)
}

// WithdrawRetirement pays amount out of the retirement sub-balance under
// the same holding/cap rules as Withdraw, plus the 1-month pre-retirement
// notice: no notice → ErrRetirementNotice; notice not yet matured →
// ErrNoticeImmature. A successful withdrawal consumes the notice. The
// early-withdrawal tax rule applies identically.
func (a *Account) WithdrawRetirement(amount Cents, at time.Time, earlyTaxRateMille int64) (TaxRemittance, error) {
	if amount <= 0 {
		return TaxRemittance{}, ErrNonPositive
	}
	if amount > a.Retirement {
		return TaxRemittance{}, ErrInsufficientRet
	}
	if !a.seasoned(at) {
		return TaxRemittance{}, ErrSeasoning
	}
	if !a.RetirementNoticeSet {
		return TaxRemittance{}, ErrRetirementNotice
	}
	if at.Before(a.RetirementNoticeMaturesAt()) {
		return TaxRemittance{}, ErrNoticeImmature
	}
	a.rollYear(at)
	if a.WithdrawalsThisYear >= MaxWithdrawalsPerYear {
		return TaxRemittance{}, ErrWithdrawalCap
	}
	a.Retirement -= amount
	a.WithdrawalsThisYear++
	a.TotalWithdrawals++
	// The notice is consumed: a further retirement withdrawal needs a new
	// 1-month notice.
	a.RetirementNoticeSet = false
	a.RetirementNoticeAt = time.Time{}
	tax := a.earlyWithdrawalTax(amount, at, earlyTaxRateMille)
	return a.recordTax(amount, tax, at, earlyTaxRateMille), nil
}

// TaxDueCents is the outstanding (unremitted) early-withdrawal tax.
func (a *Account) TaxDueCents() Cents {
	var due Cents
	for _, tr := range a.TaxRemittances {
		if !tr.Remitted {
			due += tr.TaxCents
		}
	}
	return due
}

// NFIUReportable reports whether a contribution exceeds $10,000 and must
// be reported to the NFIU within 24 hours.
func NFIUReportable(amount Cents) bool {
	return amount > NFIUReportCents
}

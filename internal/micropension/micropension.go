// Package micropension implements FR-504 / BR-17: the Personal Pension
// Plan (PPP) account, successor to the retired Micro Pension Plan (MPP),
// per the PenCom PPP Guidelines of September 2025:
//
//   - Each contribution splits CONFIGURABLY between the contingent and
//     retirement sub-balances (integer kobo, retirement derived as the
//     remainder). REGULATORY CONFLICT — the split percentage is
//     unresolved as of Oct 2026: a law-firm summary of the Sep-2025 PPP
//     Guidelines describes 50% contingent / 50% retirement (implemented
//     Wave 8, still the default), while PenCom officials (Oct 2026)
//     describe 40% contingent / 60% retirement; the gazetted circular is
//     unverified. The split is therefore per-account configurable at
//     construction (OpenWithSplit, env PPP_CONTINGENT_PCT in
//     cmd/member-svc) and OPS MUST CONFIRM the gazetted ratio before
//     go-live. This supersedes the retired MPP 40/60 split.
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
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

var (
	ErrInsufficient      = errors.New("micropension: amount exceeds contingent balance")
	ErrSeasoning         = errors.New("micropension: contingent access only 3 months after account opening")
	ErrWithdrawalCadence = errors.New("micropension: contingent withdrawals at most once every 7 days")
	ErrNonPositive       = errors.New("micropension: amount must be positive")
	// ErrSplitRange rejects a contingent split percentage outside 0–100.
	ErrSplitRange = errors.New("micropension: contingent split percent must be between 0 and 100")
	// ErrWithdrawalNotFound: no contingent withdrawal carries that ID.
	ErrWithdrawalNotFound = errors.New("micropension: contingent withdrawal not found")
	// ErrWithdrawalPaid rejects re-marking a settled withdrawal (409 at
	// the HTTP layer).
	ErrWithdrawalPaid = errors.New("micropension: contingent withdrawal already marked paid")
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
	// ContingentPct / RetirementPct are the DEFAULT PPP split (was 40/60
	// under the retired MPP). REGULATORY CONFLICT (Oct 2026): a law-firm
	// summary of the Sep-2025 PPP Guidelines gives 50/50, but PenCom
	// officials describe 40/60 and the gazette is unverified — the split
	// is per-account configurable (OpenWithSplit; env PPP_CONTINGENT_PCT
	// in cmd/member-svc, validated 0–100) and ops must confirm the
	// gazetted ratio before go-live. These constants remain the default
	// and the stable reference for engines that mirror the PPP split
	// (internal/vc).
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

// ContingentWithdrawalSLA is the 24-hour payout SLA on PPP contingent
// withdrawals (PenCom officials, Oct 2026): a contingent withdrawal must
// be PAID within 24 hours of request. Paying at exactly the deadline is
// on time; the breach test is strictly after due_at.
const ContingentWithdrawalSLA = 24 * time.Hour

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

	// OwnerID ties the account to its member/person ID so withdrawal
	// records mint globally unique IDs (<owner>-cw-<n>). Empty on legacy
	// accounts; withdrawal IDs then stay account-local (cw-<n>).
	OwnerID string `json:"owner_id,omitempty"`

	// ContingentSplitPct overrides the default ContingentPct split for
	// this account (REGULATORY CONFLICT, Oct 2026: law-firm summary says
	// 50/50, PenCom officials say 40/60, gazette unverified — ops must
	// confirm). nil = default (ContingentPct). A pointer so the valid
	// 0% edge is distinguishable from "unset" after JSON round-trips.
	ContingentSplitPct *int `json:"contingent_split_pct,omitempty"`

	// Withdrawals is the contingent-withdrawal register carrying the
	// 24-hour payout SLA clock (Wave 13 Track B; see Withdrawal).
	Withdrawals []Withdrawal `json:"withdrawals,omitempty"`

	// FormalRemittanceSince is when the first formal-sector (CPS)
	// remittance for this member was observed; drives auto-conversion.
	FormalRemittanceSince time.Time `json:"formal_remittance_since,omitempty"`
	ConvertedToCPS        bool      `json:"converted_to_cps,omitempty"`
	ConvertedAt           time.Time `json:"converted_at,omitempty"`
}

// Withdrawal is one contingent-balance withdrawal with its 24-hour payout
// SLA clock (PenCom officials, Oct 2026): due_at = requested_at + 24h.
// PaidAt is nil until the payout settles (MarkWithdrawalPaid). Breach is
// latched when a late payment settles; withdrawals still open past due_at
// are OPEN breaches, surfaced live by the SLA report (not latched here).
// Paying at exactly due_at is ON TIME (the breach test is strictly
// after).
type Withdrawal struct {
	ID          string     `json:"id"`
	Amount      money.Kobo `json:"amount_kobo"`
	RequestedAt time.Time  `json:"requested_at"`
	DueAt       time.Time  `json:"due_at"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
	Breach      bool       `json:"breach"`
}

// Open opens a PPP account; the contingent-access seasoning clock starts
// at openedAt (PPP Guidelines, Sep 2025: 3 months after account opening).
// The split is the default ContingentPct/RetirementPct.
func Open(openedAt time.Time) *Account { return &Account{OpenedAt: openedAt} }

// OpenWithSplit opens a PPP account with an explicit contingent split
// percentage (0–100; retirement gets the remainder). It exists because
// the Sep-2025 PPP split is contested (see ContingentPct): ops set the
// ratio from PPP_CONTINGENT_PCT once the gazette is confirmed, and every
// account opened afterwards carries it explicitly. The seasoning clock
// anchors at openedAt exactly as Open.
func OpenWithSplit(openedAt time.Time, contingentPct int) (*Account, error) {
	if contingentPct < 0 || contingentPct > 100 {
		return nil, ErrSplitRange
	}
	a := Open(openedAt)
	a.ContingentSplitPct = &contingentPct
	return a, nil
}

// SplitPct is the account's effective contingent split percentage: the
// per-account override when set, else the platform default ContingentPct.
func (a *Account) SplitPct() int {
	if a.ContingentSplitPct != nil {
		return *a.ContingentSplitPct
	}
	return ContingentPct
}

// SplitAmount computes the contingent/retirement split of one PPP
// contribution at contingentPct%: integer kobo via money.MulKobo (round
// half away from zero), the retirement share re-derived as the remainder
// so the pair always sums exactly to amount. internal/vc mirrors the PPP
// split through this helper so the two engines stay kobo-for-kobo
// identical (internal/vc consistency test).
func SplitAmount(amount money.Kobo, contingentPct int) (contingent, retirement money.Kobo) {
	c := money.MulKobo(amount, int64(contingentPct), 100)
	return c, amount - c
}

// Contribute splits amount at the account's effective split (SplitPct —
// default ContingentPct% contingent, remainder retirement) via
// money.MulKobo integer math; the retirement share is the exact
// remainder. The source is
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
// splits at the account's configured ratio like any other PPP
// contribution.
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
	c, r := SplitAmount(amount, a.SplitPct()) // MulKobo; retirement = remainder
	a.Contingent += c
	a.Retirement += r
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
// The retirement balance is never touchable here. Every accepted
// withdrawal is recorded with its 24-hour payout SLA clock
// (ContingentWithdrawalSLA): due_at = at + 24h, paid_at open until
// MarkWithdrawalPaid settles it.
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
	id := "cw-" + strconv.Itoa(len(a.Withdrawals)+1)
	if a.OwnerID != "" {
		id = a.OwnerID + "-" + id
	}
	a.Withdrawals = append(a.Withdrawals, Withdrawal{
		ID: id, Amount: amount, RequestedAt: at, DueAt: at.Add(ContingentWithdrawalSLA),
	})
	return nil
}

// MarkWithdrawalPaid settles a contingent withdrawal's SLA clock at
// paidAt: paying at exactly due_at is on time; strictly after latches
// the breach flag. Re-marking an already-paid withdrawal is rejected
// (ErrWithdrawalPaid) so payout evidence is never rewritten.
func (a *Account) MarkWithdrawalPaid(id string, paidAt time.Time) (*Withdrawal, error) {
	for i := range a.Withdrawals {
		w := &a.Withdrawals[i]
		if w.ID != id {
			continue
		}
		if w.PaidAt != nil {
			return nil, ErrWithdrawalPaid
		}
		w.PaidAt = &paidAt
		w.Breach = paidAt.After(w.DueAt)
		cp := *w
		return &cp, nil
	}
	return nil, ErrWithdrawalNotFound
}

// RestoreWithdrawals replaces the account's contingent-withdrawal
// register with the durable rows loaded from Postgres (Wave 14 Track B,
// NFR-10 boot restore): the durable store is authoritative for the
// 24-hour payout SLA evidence, DB-wins per account — a settled row
// restores settled (paid_at + the latched breach flag survive the
// restart; the repo's SaveWithdrawal guard already prevents a paid row
// from flipping back). The replacement is wholesale so the
// withdrawal-ID counter stays consistent: new withdrawals mint
// cw-(len(Withdrawals)+1), so after a restore the next ID follows the
// durable register with no collision. The 7-day cadence clock
// (LastContingentWithdrawal) fast-forwards to the latest restored
// request, so a withdrawal taken shortly before a restart still gates
// the next one. Callers skip accounts with no durable rows, so an
// empty rows slice is never applied over live in-memory-only registers
// (e.g. write-through degraded mode).
func (a *Account) RestoreWithdrawals(rows []Withdrawal) {
	a.Withdrawals = make([]Withdrawal, 0, len(rows))
	for _, w := range rows {
		a.Withdrawals = append(a.Withdrawals, w)
		if w.RequestedAt.After(a.LastContingentWithdrawal) {
			a.LastContingentWithdrawal = w.RequestedAt
		}
	}
}

// Withdrawal returns a copy of one recorded withdrawal by ID.
func (a *Account) Withdrawal(id string) (Withdrawal, bool) {
	for _, w := range a.Withdrawals {
		if w.ID == id {
			return w, true
		}
	}
	return Withdrawal{}, false
}

// WithdrawalRegister returns a copy of the contingent-withdrawal
// register. Open withdrawals past their SLA deadline are reported with
// breach=true evaluated against now (open breaches are live-computed,
// never latched onto the stored record until payment settles).
func (a *Account) WithdrawalRegister(now time.Time) []Withdrawal {
	out := make([]Withdrawal, 0, len(a.Withdrawals))
	for _, w := range a.Withdrawals {
		if w.PaidAt == nil && now.After(w.DueAt) {
			w.Breach = true // open breach, live view only
		}
		out = append(out, w)
	}
	return out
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

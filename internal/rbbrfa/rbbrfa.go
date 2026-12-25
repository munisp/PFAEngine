// Package rbbrfa implements the Retirement Benefits Bond Redemption Fund
// Account (RBBRFA) module (Wave 15 Track A).
//
// Under the Contributory Pension Scheme, employers — especially Federal
// and State governments transitioning from the Defined Benefits scheme —
// must fund a Retirement Benefits Bond Redemption Fund Account that pays
// retiring employees their ACCRUED RIGHTS (pre-CPS service, PRA 2014
// s.15). PenCom requires funded-status reporting against the outstanding
// accrued liability. This engine is the bond-fund accounting core:
//
//   - one bond fund per (tenant, employer) — OPEN|CLOSED; a fund closes
//     only at zero balance;
//   - allocations IN (employer appropriations, FAAC ISPO deductions,
//     bond-issuance proceeds), idempotent by caller reference — a
//     replayed ref never double-funds the account;
//   - redemptions OUT paying accrued-rights grants to retiring members,
//     fail-closed on insufficient fund balance;
//   - funded-ratio reporting vs the outstanding accrued liability. The
//     liability side is owned by Track B (internal/accrued); this engine
//     exposes the LiabilitySource seam and FAILS CLOSED — ratio null +
//     "liability unverified (source not wired)" — when the seam is
//     unwired, mirroring the PCC checker pattern (internal/pcc).
//
// Money is integer kobo (DA-03). Every money move posts to the platform
// double-entry ledger (attached via AttachLedger, house pattern from
// cmd/member-svc's money_path.go):
//
//	allocation:  Dr bond-fund:{employer} / Cr employer-appropriation:{employer}
//	             ref rbbrfa-alloc:{tenant}|{ref}
//	redemption:  Dr accrued-rights-payable:{member} / Cr bond-fund:{employer}
//	             ref rbbrfa-redeem:{tenant}|{id}
//
// Accounts are pre-opened idempotently before the first posting
// (OpenAccount + ErrAccountExist tolerated, mirroring
// ensurePenaltyCharges).
//
// Durability (NFR-10): the engine keeps fast in-memory maps and writes
// through to a Repo (internal/store.RBBRFARepo, backed by
// db/migrations/0033_rbbrfa.sql) on every mutation — best-effort,
// persist.OnError style, never fatal to the hot path; Restore rehydrates
// per tenant with DB-wins semantics. Audit records are emitted on all
// money moves (rbbrfa.allocation / rbbrfa.redemption).
package rbbrfa

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// Domain errors (mapped onto HTTP statuses by cmd/member-svc).
var (
	// ErrFundExists — OpenFund found the employer's fund already there.
	ErrFundExists = errors.New("rbbrfa: bond fund already exists for employer")
	// ErrFundNotFound — no bond fund for the employer.
	ErrFundNotFound = errors.New("rbbrfa: bond fund not found")
	// ErrFundClosed — CLOSED funds take no new allocations or redemptions.
	ErrFundClosed = errors.New("rbbrfa: bond fund is closed")
	// ErrBadAmount — amounts must be positive integer kobo.
	ErrBadAmount = errors.New("rbbrfa: amount_kobo must be > 0")
	// ErrBadSource — unknown allocation source.
	ErrBadSource = errors.New("rbbrfa: source must be APPROPRIATION|FAAC_ISPO|BOND_ISSUANCE|OTHER")
	// ErrRefRequired — the caller idempotency reference is mandatory.
	ErrRefRequired = errors.New("rbbrfa: allocation ref is required")
	// ErrMemberRequired — a redemption pays a retiring member.
	ErrMemberRequired = errors.New("rbbrfa: member_id is required")
	// ErrInsufficientFundBalance — fail-closed: a redemption may never
	// overdraw the bond fund (exact-boundary amount == balance is allowed).
	ErrInsufficientFundBalance = errors.New("rbbrfa: insufficient fund balance")
	// ErrNonZeroBalance — CloseFund requires a zero balance.
	ErrNonZeroBalance = errors.New("rbbrfa: fund balance must be zero to close")
	// ErrEmployerRequired — employer_id is mandatory.
	ErrEmployerRequired = errors.New("rbbrfa: employer_id is required")
)

// FundStatus is the bond-fund lifecycle.
type FundStatus string

const (
	// FundOpen — allocations and redemptions flow.
	FundOpen FundStatus = "OPEN"
	// FundClosed — terminal; zero balance only, no further money moves.
	FundClosed FundStatus = "CLOSED"
)

// AllocationSource is where money into the bond fund came from.
type AllocationSource string

const (
	// SourceAppropriation — employer budgetary appropriation.
	SourceAppropriation AllocationSource = "APPROPRIATION"
	// SourceFAACISPO — FAAC deduction at source via ISPO mandate.
	SourceFAACISPO AllocationSource = "FAAC_ISPO"
	// SourceBondIssuance — proceeds of a bond issuance.
	SourceBondIssuance AllocationSource = "BOND_ISSUANCE"
	// SourceOther — any other documented source.
	SourceOther AllocationSource = "OTHER"
)

// AllocationSources lists the valid allocation sources (report ordering).
var AllocationSources = []AllocationSource{
	SourceAppropriation, SourceFAACISPO, SourceBondIssuance, SourceOther,
}

// Fund is the bond redemption fund account of one employer (bond_fund).
type Fund struct {
	TenantID   string     `json:"tenant_id"`
	EmployerID string     `json:"employer_id"`
	Status     FundStatus `json:"status"`
	OpenedAt   time.Time  `json:"opened_at"`
	ClosedAt   *time.Time `json:"closed_at,omitempty"`
}

// Allocation is one money-in event (bond_allocation).
type Allocation struct {
	TenantID    string           `json:"tenant_id"`
	ID          string           `json:"id"`
	EmployerID  string           `json:"employer_id"`
	Source      AllocationSource `json:"source"`
	AmountKobo  money.Kobo       `json:"amount_kobo"`
	AllocatedAt time.Time        `json:"allocated_at"`
	Ref         string           `json:"ref"`        // caller idempotency key
	LedgerRef   string           `json:"ledger_ref"` // rbbrfa-alloc:{tenant}|{ref}
}

// Redemption is one money-out event paying an accrued-rights grant to a
// retiring member (bond_redemption).
type Redemption struct {
	TenantID        string     `json:"tenant_id"`
	ID              string     `json:"id"`
	EmployerID      string     `json:"employer_id"`
	MemberID        string     `json:"member_id"`
	AccruedRightRef string     `json:"accrued_right_ref"` // free-text seam to Track B's grant id
	AmountKobo      money.Kobo `json:"amount_kobo"`
	RedeemedAt      time.Time  `json:"redeemed_at"`
	LedgerRef       string     `json:"ledger_ref"` // rbbrfa-redeem:{tenant}|{id}
}

// Ledger account vocabulary. The journal is tenant-scoped at Post time;
// refs carry the tenant for global uniqueness (house convention from
// cmd/member-svc's penalty accounts).

// BondFundAccountID is the fund-cash account (asset) of one employer.
func BondFundAccountID(employerID string) string { return "bond-fund:" + employerID }

// AppropriationAccountID is the funding-source account (liability — the
// platform's obligation to apply employer appropriations to the fund).
func AppropriationAccountID(employerID string) string {
	return "employer-appropriation:" + employerID
}

// AccruedRightsPayableAccountID is the per-member accrued-rights payable
// account (liability) debited when a grant is paid out.
func AccruedRightsPayableAccountID(memberID string) string {
	return "accrued-rights-payable:" + memberID
}

// AllocLedgerRef is the deterministic allocation journal reference.
func AllocLedgerRef(tenant, ref string) string {
	return fmt.Sprintf("rbbrfa-alloc:%s|%s", tenant, ref)
}

// RedeemLedgerRef is the deterministic redemption journal reference.
func RedeemLedgerRef(tenant, id string) string {
	return fmt.Sprintf("rbbrfa-redeem:%s|%s", tenant, id)
}

// Audit actions on money moves (WORM chain, NFR-05).
const (
	ActionAllocation = "rbbrfa.allocation"
	ActionRedemption = "rbbrfa.redemption"
)

// LiabilitySource is the outstanding-accrued-liability seam owned by
// Track B (internal/accrued): the total accrued rights still payable for
// the employer's pre-CPS service members. Wire it via SetLiabilitySource.
// Fail-closed: with no source wired, FundStatus reports the ratio as
// null + "liability unverified (source not wired)" — an unwired seam
// never silently produces a clean funded status (mirrors internal/pcc).
type LiabilitySource interface {
	// OutstandingAccruedLiability returns the employer's outstanding
	// accrued-rights liability (integer kobo) as of `at`.
	OutstandingAccruedLiability(ctx context.Context, tenantID, employerID string, at time.Time) (money.Kobo, error)
}

// LiabilitySourceFunc adapts a function to LiabilitySource.
type LiabilitySourceFunc func(ctx context.Context, tenantID, employerID string, at time.Time) (money.Kobo, error)

// OutstandingAccruedLiability implements LiabilitySource.
func (f LiabilitySourceFunc) OutstandingAccruedLiability(ctx context.Context, tenantID, employerID string, at time.Time) (money.Kobo, error) {
	return f(ctx, tenantID, employerID, at)
}

// Ledger is the slice of the platform ledger the engine needs
// (*ledger.Ledger satisfies it; tests stub it).
type Ledger interface {
	OpenAccount(ledger.Account) error
	Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error)
}

// StatusView is the funded-status projection: fund balance, money-in /
// money-out totals and the funded ratio against the outstanding accrued
// liability (null when the LiabilitySource seam is unwired or the
// liability is zero — never a fabricated ratio).
type StatusView struct {
	Fund
	BalanceKobo          money.Kobo  `json:"balance_kobo"`
	TotalAllocatedKobo   money.Kobo  `json:"total_allocated_kobo"`
	TotalRedeemedKobo    money.Kobo  `json:"total_redeemed_kobo"`
	Allocations          int         `json:"allocations"`
	Redemptions          int         `json:"redemptions"`
	LiabilityVerified    bool        `json:"liability_verified"`
	OutstandingLiability *money.Kobo `json:"outstanding_liability_kobo"` // null when unverified
	FundedRatioMille     *int        `json:"funded_ratio_mille"`         // null when unverified or zero liability
	Underfunded          bool        `json:"underfunded"`
	LiabilityNote        string      `json:"liability_note,omitempty"`
}

// Repo is the durable store contract (db/migrations/0033_rbbrfa.sql; the
// Postgres implementation is internal/store.RBBRFARepo). All methods are
// ctx-first; a nil concrete repo is a safe no-op (platform nil-safe repo
// convention).
type Repo interface {
	// SaveFund upserts one fund keyed (tenant, employer).
	SaveFund(ctx context.Context, f Fund) error
	// SaveAllocation upserts one allocation keyed (tenant, id).
	SaveAllocation(ctx context.Context, a Allocation) error
	// SaveRedemption upserts one redemption keyed (tenant, id).
	SaveRedemption(ctx context.Context, r Redemption) error
	// LoadAll lists a tenant's funds, allocations and redemptions for
	// boot restore, oldest first.
	LoadAll(ctx context.Context, tenantID string) ([]Fund, []Allocation, []Redemption, error)
}

// Engine is the RBBRFA bond-fund accounting engine: in-memory maps with
// best-effort write-through to the Repo, ledger postings on every money
// move, per-tenant DB-wins Restore and WORM audit records.
type Engine struct {
	mu          sync.Mutex
	funds       map[string]map[string]*Fund       // tenant -> employer -> fund
	allocations map[string]map[string]*Allocation // tenant -> id -> allocation
	allocByRef  map[string]map[string]string      // tenant -> ref -> allocation id
	redemptions map[string]map[string]*Redemption // tenant -> id -> redemption
	allocSeq    map[string]int
	redeemSeq   map[string]int
	restored    map[string]bool
	repo        Repo
	audit       *audit.Store // nil-safe
	ledger      Ledger       // nil-safe (money moves then skip posting)
	liability   LiabilitySource
	now         func() time.Time
}

// NewEngine returns an empty engine. audit may be nil (audit emission is
// skipped); repo may be nil (in-memory mode).
func NewEngine(a *audit.Store, repo Repo) *Engine {
	return &Engine{
		funds:       map[string]map[string]*Fund{},
		allocations: map[string]map[string]*Allocation{},
		allocByRef:  map[string]map[string]string{},
		redemptions: map[string]map[string]*Redemption{},
		allocSeq:    map[string]int{},
		redeemSeq:   map[string]int{},
		restored:    map[string]bool{},
		audit:       a,
		repo:        repo,
		now:         func() time.Time { return time.Now().UTC() },
	}
}

// AttachRepo wires the durable write-through repo (nil-safe).
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo (house convention).
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// AttachLedger wires the platform double-entry ledger (nil-safe: with no
// ledger the engine keeps the records but skips posting).
func (e *Engine) AttachLedger(l Ledger) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ledger = l
}

// SetLiabilitySource wires the outstanding-accrued-liability seam (Track
// B's internal/accrued implementation). Nil restores fail-closed
// "unverified" behaviour.
func (e *Engine) SetLiabilitySource(s LiabilitySource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.liability = s
}

// SetClock overrides the clock (tests only).
func (e *Engine) SetClock(now func() time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = now
}

func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

func (e *Engine) seams() (Ledger, LiabilitySource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ledger, e.liability
}

func (e *Engine) tenantFunds(tenant string) map[string]*Fund {
	m, ok := e.funds[tenant]
	if !ok {
		m = map[string]*Fund{}
		e.funds[tenant] = m
	}
	return m
}

func (e *Engine) tenantAllocs(tenant string) map[string]*Allocation {
	m, ok := e.allocations[tenant]
	if !ok {
		m = map[string]*Allocation{}
		e.allocations[tenant] = m
	}
	return m
}

func (e *Engine) tenantRedeems(tenant string) map[string]*Redemption {
	m, ok := e.redemptions[tenant]
	if !ok {
		m = map[string]*Redemption{}
		e.redemptions[tenant] = m
	}
	return m
}

// ensureAccount opens a ledger account idempotently (OpenAccount +
// ErrAccountExist tolerated), mirroring cmd/member-svc's
// ensurePenaltyCharges.
func ensureAccount(l Ledger, a ledger.Account) error {
	if err := l.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	return nil
}

// OpenFund opens the employer's bond redemption fund (one per employer).
// The fund-cash ledger account is pre-opened idempotently. A second
// OpenFund for the same employer returns the existing fund with
// ErrFundExists; re-opening a CLOSED fund is rejected (ErrFundClosed).
func (e *Engine) OpenFund(ctx context.Context, tenant, employerID string) (Fund, error) {
	tenant = strings.TrimSpace(tenant)
	employerID = strings.TrimSpace(employerID)
	if employerID == "" {
		return Fund{}, ErrEmployerRequired
	}
	lg, _ := e.seams()
	e.mu.Lock()
	m := e.tenantFunds(tenant)
	if f, ok := m[employerID]; ok {
		out := *f
		e.mu.Unlock()
		if out.Status == FundClosed {
			return out, ErrFundClosed
		}
		return out, ErrFundExists
	}
	f := &Fund{
		TenantID:   tenant,
		EmployerID: employerID,
		Status:     FundOpen,
		OpenedAt:   e.now(),
	}
	m[employerID] = f
	out := *f
	e.mu.Unlock()
	if lg != nil {
		if err := ensureAccount(lg, ledger.Account{
			ID: BondFundAccountID(employerID), TenantID: tenant,
			Name: "Bond redemption fund " + employerID, Type: ledger.Asset, Currency: "NGN",
		}); err != nil {
			return Fund{}, fmt.Errorf("bond fund account: %w", err)
		}
	}
	e.writeFund(out)
	return out, nil
}

// Fund returns one employer's fund; found=false when absent.
func (e *Engine) Fund(tenant, employerID string) (Fund, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.funds[tenant][employerID]
	if !ok {
		return Fund{}, false
	}
	return *f, true
}

// Funds lists a tenant's bond funds, ordered by employer id.
func (e *Engine) Funds(tenant string) []Fund {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Fund, 0, len(e.funds[tenant]))
	for _, f := range e.funds[tenant] {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EmployerID < out[j].EmployerID })
	return out
}

// Allocations lists a tenant's allocations (optionally employer-filtered),
// oldest first.
func (e *Engine) Allocations(tenant, employerID string) []Allocation {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Allocation{}
	for _, a := range e.allocations[tenant] {
		if employerID == "" || a.EmployerID == employerID {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AllocatedAt.Equal(out[j].AllocatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].AllocatedAt.Before(out[j].AllocatedAt)
	})
	return out
}

// Redemptions lists a tenant's redemptions (optionally employer-filtered),
// oldest first.
func (e *Engine) Redemptions(tenant, employerID string) []Redemption {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Redemption{}
	for _, r := range e.redemptions[tenant] {
		if employerID == "" || r.EmployerID == employerID {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RedeemedAt.Equal(out[j].RedeemedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].RedeemedAt.Before(out[j].RedeemedAt)
	})
	return out
}

// AllocationInput carries the caller-supplied allocation fields.
type AllocationInput struct {
	EmployerID string
	Source     AllocationSource
	AmountKobo money.Kobo
	Ref        string // caller idempotency key — mandatory
}

// RecordAllocation records money into the bond fund. Idempotent by ref:
// a replayed ref returns the existing allocation with duplicate=true and
// never re-posts the ledger entry. Otherwise the engine posts
// Dr bond-fund:{employer} / Cr employer-appropriation:{employer} with ref
// rbbrfa-alloc:{tenant}|{ref} and audits rbbrfa.allocation.
func (e *Engine) RecordAllocation(ctx context.Context, tenant string, in AllocationInput) (Allocation, bool, error) {
	tenant = strings.TrimSpace(tenant)
	in.EmployerID = strings.TrimSpace(in.EmployerID)
	in.Ref = strings.TrimSpace(in.Ref)
	if in.Ref == "" {
		return Allocation{}, false, ErrRefRequired
	}
	if in.AmountKobo <= 0 {
		return Allocation{}, false, ErrBadAmount
	}
	if !validSource(in.Source) {
		return Allocation{}, false, ErrBadSource
	}
	lg, _ := e.seams()
	e.mu.Lock()
	if id, ok := e.allocByRef[tenant][in.Ref]; ok {
		a := e.allocations[tenant][id]
		out := *a
		e.mu.Unlock()
		return out, true, nil
	}
	f, ok := e.funds[tenant][in.EmployerID]
	if !ok {
		e.mu.Unlock()
		return Allocation{}, false, ErrFundNotFound
	}
	if f.Status != FundOpen {
		e.mu.Unlock()
		return Allocation{}, false, ErrFundClosed
	}
	e.allocSeq[tenant]++
	a := &Allocation{
		TenantID:    tenant,
		ID:          fmt.Sprintf("bal-%d", e.allocSeq[tenant]),
		EmployerID:  in.EmployerID,
		Source:      in.Source,
		AmountKobo:  in.AmountKobo,
		AllocatedAt: e.now(),
		Ref:         in.Ref,
		LedgerRef:   AllocLedgerRef(tenant, in.Ref),
	}
	e.tenantAllocs(tenant)[a.ID] = a
	refs := e.allocByRef[tenant]
	if refs == nil {
		refs = map[string]string{}
		e.allocByRef[tenant] = refs
	}
	refs[a.Ref] = a.ID
	out := *a
	e.mu.Unlock()
	if lg != nil {
		if err := ensureAccount(lg, ledger.Account{
			ID: BondFundAccountID(in.EmployerID), TenantID: tenant,
			Name: "Bond redemption fund " + in.EmployerID, Type: ledger.Asset, Currency: "NGN",
		}); err != nil {
			return Allocation{}, false, fmt.Errorf("bond fund account: %w", err)
		}
		if err := ensureAccount(lg, ledger.Account{
			ID: AppropriationAccountID(in.EmployerID), TenantID: tenant,
			Name: "Employer appropriation " + in.EmployerID, Type: ledger.Liability, Currency: "NGN",
		}); err != nil {
			return Allocation{}, false, fmt.Errorf("appropriation account: %w", err)
		}
		if _, err := lg.Post(tenant,
			fmt.Sprintf("RBBRFA allocation %s (%s)", in.Ref, in.Source), a.LedgerRef,
			[]ledger.Posting{
				{AccountID: BondFundAccountID(in.EmployerID), Debit: a.AmountKobo},
				{AccountID: AppropriationAccountID(in.EmployerID), Credit: a.AmountKobo},
			}); err != nil {
			return Allocation{}, false, fmt.Errorf("allocation post %s: %w", a.LedgerRef, err)
		}
	}
	e.writeAllocation(out)
	e.appendAudit(audit.Record{
		TenantID: tenant, Actor: "member-svc", Action: ActionAllocation,
		EntityType: "bond_fund", EntityID: in.EmployerID,
		After: map[string]any{
			"allocation_id": a.ID, "ref": a.Ref, "source": string(a.Source),
			"amount_kobo": int64(a.AmountKobo), "ledger_ref": a.LedgerRef,
		},
	})
	return out, false, nil
}

// RedemptionInput carries the caller-supplied redemption fields.
type RedemptionInput struct {
	EmployerID      string
	MemberID        string
	AccruedRightRef string // free-text seam to Track B's grant id
	AmountKobo      money.Kobo
}

// RecordRedemption pays one accrued-rights grant out of the bond fund to
// a retiring member. Fail-closed: the redemption may never overdraw the
// fund (ErrInsufficientFundBalance; the exact-boundary amount == balance
// is allowed and drains the fund to zero). Posts
// Dr accrued-rights-payable:{member} / Cr bond-fund:{employer} with ref
// rbbrfa-redeem:{tenant}|{id} and audits rbbrfa.redemption.
func (e *Engine) RecordRedemption(ctx context.Context, tenant string, in RedemptionInput) (Redemption, error) {
	tenant = strings.TrimSpace(tenant)
	in.EmployerID = strings.TrimSpace(in.EmployerID)
	in.MemberID = strings.TrimSpace(in.MemberID)
	if in.MemberID == "" {
		return Redemption{}, ErrMemberRequired
	}
	if in.AmountKobo <= 0 {
		return Redemption{}, ErrBadAmount
	}
	lg, _ := e.seams()
	e.mu.Lock()
	f, ok := e.funds[tenant][in.EmployerID]
	if !ok {
		e.mu.Unlock()
		return Redemption{}, ErrFundNotFound
	}
	if f.Status != FundOpen {
		e.mu.Unlock()
		return Redemption{}, ErrFundClosed
	}
	balance := e.balanceLocked(tenant, in.EmployerID)
	if in.AmountKobo > balance {
		e.mu.Unlock()
		return Redemption{}, fmt.Errorf("%w: requested %d kobo, balance %d kobo",
			ErrInsufficientFundBalance, int64(in.AmountKobo), int64(balance))
	}
	e.redeemSeq[tenant]++
	r := &Redemption{
		TenantID:        tenant,
		ID:              fmt.Sprintf("brd-%d", e.redeemSeq[tenant]),
		EmployerID:      in.EmployerID,
		MemberID:        in.MemberID,
		AccruedRightRef: strings.TrimSpace(in.AccruedRightRef),
		AmountKobo:      in.AmountKobo,
		RedeemedAt:      e.now(),
	}
	r.LedgerRef = RedeemLedgerRef(tenant, r.ID)
	e.tenantRedeems(tenant)[r.ID] = r
	out := *r
	e.mu.Unlock()
	if lg != nil {
		if err := ensureAccount(lg, ledger.Account{
			ID: AccruedRightsPayableAccountID(in.MemberID), TenantID: tenant,
			Name: "Accrued rights payable " + in.MemberID, Type: ledger.Liability, Currency: "NGN",
		}); err != nil {
			return Redemption{}, fmt.Errorf("accrued-rights account: %w", err)
		}
		if _, err := lg.Post(tenant,
			fmt.Sprintf("RBBRFA redemption %s -> member %s", r.ID, in.MemberID), r.LedgerRef,
			[]ledger.Posting{
				{AccountID: AccruedRightsPayableAccountID(in.MemberID), Debit: r.AmountKobo},
				{AccountID: BondFundAccountID(in.EmployerID), Credit: r.AmountKobo},
			}); err != nil {
			return Redemption{}, fmt.Errorf("redemption post %s: %w", r.LedgerRef, err)
		}
	}
	e.writeRedemption(out)
	e.appendAudit(audit.Record{
		TenantID: tenant, Actor: "member-svc", Action: ActionRedemption,
		EntityType: "bond_fund", EntityID: in.EmployerID,
		After: map[string]any{
			"redemption_id": r.ID, "member_id": r.MemberID,
			"accrued_right_ref": r.AccruedRightRef,
			"amount_kobo":       int64(r.AmountKobo), "ledger_ref": r.LedgerRef,
		},
	})
	return out, nil
}

// balanceLocked computes the fund balance (allocations − redemptions).
// Caller holds e.mu.
func (e *Engine) balanceLocked(tenant, employerID string) money.Kobo {
	var bal money.Kobo
	for _, a := range e.allocations[tenant] {
		if a.EmployerID == employerID {
			bal += a.AmountKobo
		}
	}
	for _, r := range e.redemptions[tenant] {
		if r.EmployerID == employerID {
			bal -= r.AmountKobo
		}
	}
	return bal
}

// FundStatus projects the employer's funded status: balance, money-in /
// money-out totals, and the funded ratio against the outstanding accrued
// liability from the LiabilitySource seam. Fail-closed: with the seam
// unwired (or erroring) the ratio is null and LiabilityNote records
// "liability unverified (...)" — a clean funded status is never
// fabricated.
func (e *Engine) FundStatus(ctx context.Context, tenant, employerID string) (StatusView, error) {
	_, liability := e.seams()
	e.mu.Lock()
	f, ok := e.funds[tenant][employerID]
	if !ok {
		e.mu.Unlock()
		return StatusView{}, ErrFundNotFound
	}
	v := StatusView{Fund: *f, BalanceKobo: e.balanceLocked(tenant, employerID)}
	for _, a := range e.allocations[tenant] {
		if a.EmployerID == employerID {
			v.TotalAllocatedKobo += a.AmountKobo
			v.Allocations++
		}
	}
	for _, r := range e.redemptions[tenant] {
		if r.EmployerID == employerID {
			v.TotalRedeemedKobo += r.AmountKobo
			v.Redemptions++
		}
	}
	e.mu.Unlock()
	switch {
	case liability == nil:
		v.LiabilityNote = "liability unverified (source not wired)"
	default:
		liab, err := liability.OutstandingAccruedLiability(ctx, tenant, employerID, e.now())
		if err != nil {
			v.LiabilityNote = fmt.Sprintf("liability unverified (source error: %v)", err)
			break
		}
		v.LiabilityVerified = true
		v.OutstandingLiability = &liab
		if liab > 0 {
			ratio := int(v.BalanceKobo * 1000 / liab)
			v.FundedRatioMille = &ratio
			v.Underfunded = v.BalanceKobo < liab
		} else {
			v.LiabilityNote = "no outstanding accrued liability"
		}
	}
	return v, nil
}

// CloseFund closes the employer's bond fund. Fail-closed: only a zero
// balance closes (ErrNonZeroBalance otherwise); a CLOSED fund rejects all
// further money moves.
func (e *Engine) CloseFund(ctx context.Context, tenant, employerID string) (Fund, error) {
	e.mu.Lock()
	f, ok := e.funds[tenant][employerID]
	if !ok {
		e.mu.Unlock()
		return Fund{}, ErrFundNotFound
	}
	if f.Status == FundClosed {
		out := *f
		e.mu.Unlock()
		return out, nil // idempotent re-close
	}
	if bal := e.balanceLocked(tenant, employerID); bal != 0 {
		e.mu.Unlock()
		return Fund{}, fmt.Errorf("%w: balance %d kobo", ErrNonZeroBalance, int64(bal))
	}
	now := e.now()
	f.Status = FundClosed
	f.ClosedAt = &now
	out := *f
	e.mu.Unlock()
	e.writeFund(out)
	return out, nil
}

// writeFund / writeAllocation / writeRedemption persist best-effort in the
// platform's persist.OnError style: a repo failure is reported, never
// fatal to the hot path. A nil repo is a no-op.
func (e *Engine) writeFund(f Fund) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveFund(context.Background(), f); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeAllocation(a Allocation) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveAllocation(context.Background(), a); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeRedemption(r Redemption) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveRedemption(context.Background(), r); err != nil {
			persist.OnError(err)
		}
	}
}

// appendAudit appends a WORM audit record (nil-safe).
func (e *Engine) appendAudit(r audit.Record) {
	if e.audit != nil {
		e.audit.Append(r)
	}
}

// Restore rehydrates the tenant's funds, allocations and redemptions from
// the durable repo with DB-wins-per-id semantics: rows the DB holds
// replace any in-memory entry under the same id, while in-memory entries
// the DB does not know are kept. Idempotent per tenant; a nil repo is a
// no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	funds, allocs, redeems, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	fm := e.tenantFunds(tenant)
	for _, f := range funds {
		f := f
		fm[f.EmployerID] = &f
	}
	am := e.tenantAllocs(tenant)
	refs := e.allocByRef[tenant]
	if refs == nil {
		refs = map[string]string{}
		e.allocByRef[tenant] = refs
	}
	for _, a := range allocs {
		a := a
		am[a.ID] = &a
		refs[a.Ref] = a.ID
		// Keep the id counter ahead of any restored bal-<n> id so a
		// post-restore allocation never collides.
		if n, cerr := strconv.Atoi(strings.TrimPrefix(a.ID, "bal-")); cerr == nil && n > e.allocSeq[tenant] {
			e.allocSeq[tenant] = n
		}
	}
	rm := e.tenantRedeems(tenant)
	for _, r := range redeems {
		r := r
		rm[r.ID] = &r
		if n, cerr := strconv.Atoi(strings.TrimPrefix(r.ID, "brd-")); cerr == nil && n > e.redeemSeq[tenant] {
			e.redeemSeq[tenant] = n
		}
	}
	e.restored[tenant] = true
	return nil
}

// Restored reports whether Restore has run for the tenant (lazy
// per-tenant rehydration in the services).
func (e *Engine) Restored(tenant string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restored[tenant]
}

func validSource(s AllocationSource) bool {
	switch s {
	case SourceAppropriation, SourceFAACISPO, SourceBondIssuance, SourceOther:
		return true
	}
	return false
}

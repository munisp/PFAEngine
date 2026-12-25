// Package accrued implements the Wave 15 Track B accrued-rights actuarial
// valuation: employees who worked under the Defined Benefits scheme before
// CPS adoption carry ACCRUED PENSION RIGHTS the employer must fund
// (federally via a COBRA-issued bond; for states via the RBBRFA — the fund
// side is Wave 15 Track A, internal/rbbrfa, which consumes this package's
// Outstanding seam for its funded-ratio liability source).
//
// THE MODEL IS AN ASSUMED-MODEL: it is a deterministic, parametric
// present-value computation whose parameters (accrual rate, salary
// escalation, discount rate, retirement age, life expectancy) are inputs
// supplied per valuation run. EVERY API response carrying its results is
// flagged actuarial_review_required=true: the numbers are bond-
// documentation inputs, not actuarial sign-off. A qualified actuary must
// review the assumptions before the run is submitted.
//
// Batch input (decoupled from the member engine by design): the valuation
// takes explicit per-member rows (member_ref, dob, hire_date,
// transition_date, terminal annual salary). The Wave 10 legacy ingestion
// (internal/legacy, AES/CPFA/ABS entitlement batches) is the documented
// FEEDER of these batches — operators stage rows from the migrated legacy
// books — but this package never reads member-engine state directly, so a
// valuation is exactly reproducible from its stored payload.
//
// All money is integer kobo (DA-03, internal/money); all factors are
// integers. See factors.go for the exact factor model, composition rule
// (mirroring internal/advisory's documented rate composition), rounding
// rules, and the fail-closed validation policy.
package accrued

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// RunStatus is the valuation-run lifecycle state.
type RunStatus string

const (
	// StatusComputed: the engine has computed the run; awaiting the
	// dual-control review.
	StatusComputed RunStatus = "COMPUTED"
	// StatusReviewed: a reviewer OTHER than the computer has signed the
	// run off (maker-checker).
	StatusReviewed RunStatus = "REVIEWED"
	// StatusSubmitted: terminal — this is the version sent for bond
	// documentation. Only SUBMITTED runs feed Outstanding.
	StatusSubmitted RunStatus = "SUBMITTED"
)

// Validation / lifecycle errors (mapped to HTTP at the route layer).
var (
	ErrBadAccrualRate     = errors.New("accrued: accrual_rate_mille must be in [1, 1000]")
	ErrBadEscalation      = errors.New("accrued: salary_escalation_bps must be in [0, 3000]")
	ErrBadDiscount        = errors.New("accrued: discount_bps must be in [1, 3000]")
	ErrNetNonPositive     = errors.New("accrued: net rate must be positive — discount must exceed escalation (fail-closed, no silent floor)")
	ErrBadRetirementAge   = errors.New("accrued: retirement_age must be in [50, 75]")
	ErrBadLifeExpectancy  = errors.New("accrued: life_expectancy_years must be in (retirement_age, 120]")
	ErrEmployerRequired   = errors.New("accrued: employer_id is required")
	ErrNoRows             = errors.New("accrued: at least one member row is required")
	ErrMemberRefRequired  = errors.New("accrued: member_ref is required")
	ErrDuplicateMemberRef = errors.New("accrued: duplicate member_ref in batch")
	ErrBadDates           = errors.New("accrued: require dob <= hire_date <= transition_date")
	ErrBadSalary          = errors.New("accrued: terminal_annual_salary_kobo must be in (0, 10000000000]")
	ErrRunNotFound        = errors.New("accrued: valuation run not found")
	ErrRightNotFound      = errors.New("accrued: member not found in run")
	ErrRunTerminal        = errors.New("accrued: run is SUBMITTED (terminal)")
	ErrNotReviewed        = errors.New("accrued: run must be REVIEWED before submission")
	ErrNotSubmitted       = errors.New("accrued: redemptions only against a SUBMITTED run")
	ErrDualControl        = errors.New("accrued: reviewer must differ from the run computer (dual control)")
	ErrBadRedeemAmount    = errors.New("accrued: redeem amount must be positive")
	ErrOverRedeem         = errors.New("accrued: redemption exceeds the member's remaining accrued balance")
)

// Params are the actuarial assumptions for one valuation run. They are
// stored verbatim on the run (params jsonb) so every computed kobo is
// exactly reproducible.
type Params struct {
	// AccrualRateMille is the per-mille of terminal annual salary accrued
	// per year of pre-CPS service (e.g. 20 = 2.0% per service year).
	AccrualRateMille int64 `json:"accrual_rate_mille"`
	// SalaryEscalationBps is the assumed annual salary-growth rate from
	// the transition date to retirement, in basis points.
	SalaryEscalationBps int64 `json:"salary_escalation_bps"`
	// DiscountBps is the annual discount rate in basis points.
	DiscountBps int64 `json:"discount_bps"`
	// RetirementAge is the assumed retirement age (years).
	RetirementAge int `json:"retirement_age"`
	// LifeExpectancyYears is the annuity payout horizon anchor (years).
	LifeExpectancyYears int `json:"life_expectancy_years"`
}

// Validate enforces the fail-closed parameter bounds (documented in
// factors.go): any out-of-envelope assumption rejects the whole run rather
// than silently computing a nonsense liability.
func (p Params) Validate() error {
	if p.AccrualRateMille < 1 || p.AccrualRateMille > 1000 {
		return ErrBadAccrualRate
	}
	if p.SalaryEscalationBps < 0 || p.SalaryEscalationBps > 3000 {
		return ErrBadEscalation
	}
	if p.DiscountBps < 1 || p.DiscountBps > 3000 {
		return ErrBadDiscount
	}
	if p.RetirementAge < 50 || p.RetirementAge > 75 {
		return ErrBadRetirementAge
	}
	if p.LifeExpectancyYears <= p.RetirementAge || p.LifeExpectancyYears > 120 {
		return ErrBadLifeExpectancy
	}
	if netBps(p.DiscountBps, p.SalaryEscalationBps) <= 0 {
		return ErrNetNonPositive
	}
	return nil
}

// Row is one member's valuation input (see the package doc: staged from
// the legacy ingestion books, supplied explicitly per batch).
type Row struct {
	MemberRef                string     `json:"member_ref"`
	DOB                      time.Time  `json:"dob"`
	HireDate                 time.Time  `json:"hire_date"`
	TransitionDate           time.Time  `json:"transition_date"`
	TerminalAnnualSalaryKobo money.Kobo `json:"terminal_annual_salary_kobo"`
}

// Right is one member's computed accrued right within a run.
type Right struct {
	TenantID                 string     `json:"tenant_id"`
	RunID                    string     `json:"run_id"`
	MemberRef                string     `json:"member_ref"`
	DOB                      time.Time  `json:"dob"`
	HireDate                 time.Time  `json:"hire_date"`
	TransitionDate           time.Time  `json:"transition_date"`
	TerminalAnnualSalaryKobo money.Kobo `json:"terminal_annual_salary_kobo"`
	// ServiceYearsMille is the pre-CPS service in years ×1000 (completed
	// months hire→transition ×1000/12, truncated).
	ServiceYearsMille int64 `json:"service_years_mille"`
	// AnnualPensionKobo is B: the annual pension at retirement before the
	// present-value factors (salary × accrual rate × service years).
	AnnualPensionKobo money.Kobo `json:"annual_pension_kobo"`
	// AccruedKobo is the accrued right: B with the escalation, annuity
	// and discount factors applied (see factors.go).
	AccruedKobo money.Kobo `json:"accrued_kobo"`
	// RedeemedKobo accumulates redemptions posted against this right
	// (Redeem); Outstanding nets it down. Never exceeds AccruedKobo.
	RedeemedKobo money.Kobo `json:"redeemed_kobo"`
	Factors      Factors    `json:"factors"`
}

// Remaining is the member's un-redeemed accrued balance.
func (r Right) Remaining() money.Kobo { return r.AccruedKobo - r.RedeemedKobo }

// Run is one accrued-rights valuation batch.
type Run struct {
	TenantID         string     `json:"tenant_id"`
	ID               string     `json:"id"` // avr-<n>, engine-assigned
	EmployerID       string     `json:"employer_id"`
	Params           Params     `json:"params"`
	Status           RunStatus  `json:"status"`
	Members          int        `json:"members"`
	TotalAccruedKobo money.Kobo `json:"total_accrued_kobo"`
	ComputedBy       string     `json:"computed_by"`
	ComputedAt       time.Time  `json:"computed_at"`
	ReviewedBy       string     `json:"reviewed_by,omitempty"`
	ReviewedAt       *time.Time `json:"reviewed_at,omitempty"`
	SubmittedAt      *time.Time `json:"submitted_at,omitempty"`
	Notes            string     `json:"notes,omitempty"`
}

// Engine is the in-memory valuation register. Safe for concurrent use.
// Write-through to a Repo (internal/store.AccruedRepo, backed by
// db/migrations/0034_accrued.sql) on every mutation — best-effort,
// persist.OnError style; Restore rehydrates a tenant DB-wins per record.
type Engine struct {
	mu       sync.Mutex
	runs     map[string]map[string]Run              // tenant → id → run
	rights   map[string]map[string]map[string]Right // tenant → runID → memberRef → right
	seq      int
	repo     Repo
	restored map[string]bool
}

// NewEngine returns an empty engine (in-memory until AttachRepo).
func NewEngine() *Engine {
	return &Engine{
		runs:     map[string]map[string]Run{},
		rights:   map[string]map[string]map[string]Right{},
		restored: map[string]bool{},
	}
}

// RunValuation validates the params and the whole batch (all-or-nothing),
// computes every member's accrued right with the deterministic factor
// model, and records the run COMPUTED. The caller (route layer) stamps
// computed_by from the verified claims; the dual-control review must come
// from a different identity.
func (e *Engine) RunValuation(tenant, employer string, p Params, rows []Row, computedBy string, now time.Time) (Run, []Right, error) {
	if strings.TrimSpace(employer) == "" {
		return Run{}, nil, ErrEmployerRequired
	}
	if err := p.Validate(); err != nil {
		return Run{}, nil, err
	}
	if len(rows) == 0 {
		return Run{}, nil, ErrNoRows
	}
	seen := map[string]bool{}
	rights := make([]Right, 0, len(rows))
	var total money.Kobo
	for _, row := range rows {
		ref := strings.TrimSpace(row.MemberRef)
		if ref == "" {
			return Run{}, nil, ErrMemberRefRequired
		}
		if seen[ref] {
			return Run{}, nil, fmt.Errorf("%w: %s", ErrDuplicateMemberRef, ref)
		}
		seen[ref] = true
		if row.DOB.IsZero() || row.HireDate.Before(row.DOB) || row.TransitionDate.Before(row.HireDate) {
			return Run{}, nil, fmt.Errorf("%w (member %s)", ErrBadDates, ref)
		}
		if row.TerminalAnnualSalaryKobo <= 0 || row.TerminalAnnualSalaryKobo > 10_000_000_000 {
			return Run{}, nil, fmt.Errorf("%w (member %s)", ErrBadSalary, ref)
		}
		right, err := computeRight(tenant, ref, p, row)
		if err != nil {
			return Run{}, nil, fmt.Errorf("member %s: %w", ref, err)
		}
		rights = append(rights, right)
		total += right.AccruedKobo
	}
	e.mu.Lock()
	e.seq++
	run := Run{
		TenantID: tenant, ID: "avr-" + strconv.Itoa(e.seq),
		EmployerID: employer, Params: p, Status: StatusComputed,
		Members: len(rights), TotalAccruedKobo: total,
		ComputedBy: computedBy, ComputedAt: now.UTC(),
	}
	rm := e.runs[tenant]
	if rm == nil {
		rm = map[string]Run{}
		e.runs[tenant] = rm
	}
	rm[run.ID] = run
	rgm := e.rights[tenant]
	if rgm == nil {
		rgm = map[string]map[string]Right{}
		e.rights[tenant] = rgm
	}
	perRun := map[string]Right{}
	for i := range rights {
		rights[i].RunID = run.ID
		perRun[rights[i].MemberRef] = rights[i]
	}
	rgm[run.ID] = perRun
	e.mu.Unlock()
	e.writeThroughRun(run)
	for _, r := range rights {
		e.writeThroughRight(r)
	}
	return run, rights, nil
}

// ReviewRun is the dual-control sign-off: COMPUTED → REVIEWED, and the
// reviewer must differ from the computer (maker-checker). Idempotent on an
// already-REVIEWED run; a SUBMITTED run is terminal (ErrRunTerminal).
func (e *Engine) ReviewRun(tenant, runID, reviewer string, now time.Time) (Run, error) {
	e.mu.Lock()
	run, ok := e.runs[tenant][runID]
	if !ok {
		e.mu.Unlock()
		return Run{}, ErrRunNotFound
	}
	switch run.Status {
	case StatusSubmitted:
		e.mu.Unlock()
		return Run{}, ErrRunTerminal
	case StatusReviewed:
		e.mu.Unlock()
		return run, nil // idempotent
	}
	if reviewer == run.ComputedBy {
		e.mu.Unlock()
		return Run{}, ErrDualControl
	}
	run.Status = StatusReviewed
	run.ReviewedBy = reviewer
	at := now.UTC()
	run.ReviewedAt = &at
	e.runs[tenant][runID] = run
	e.mu.Unlock()
	e.writeThroughRun(run)
	return run, nil
}

// SubmitRun marks a REVIEWED run SUBMITTED — the terminal version sent
// for bond documentation and the only status Outstanding counts.
// Idempotent on an already-SUBMITTED run; a merely-COMPUTED run cannot
// skip the review gate.
func (e *Engine) SubmitRun(tenant, runID string, now time.Time) (Run, error) {
	e.mu.Lock()
	run, ok := e.runs[tenant][runID]
	if !ok {
		e.mu.Unlock()
		return Run{}, ErrRunNotFound
	}
	switch run.Status {
	case StatusSubmitted:
		e.mu.Unlock()
		return run, nil // idempotent
	case StatusComputed:
		e.mu.Unlock()
		return Run{}, ErrNotReviewed
	}
	run.Status = StatusSubmitted
	at := now.UTC()
	run.SubmittedAt = &at
	e.runs[tenant][runID] = run
	e.mu.Unlock()
	e.writeThroughRun(run)
	return run, nil
}

// Redeem is the redemption hook called when a redemption happens against
// a grant: it marks amount kobo of the member's accrued right as redeemed
// so Outstanding nets down. Only SUBMITTED runs accept redemptions; the
// cumulative redeemed amount can never exceed the member's accrued right
// (fail-closed: ErrOverRedeem → 422 at the route layer).
func (e *Engine) Redeem(tenant, runID, memberRef string, amount money.Kobo) (Right, error) {
	if amount <= 0 {
		return Right{}, ErrBadRedeemAmount
	}
	e.mu.Lock()
	run, ok := e.runs[tenant][runID]
	if !ok {
		e.mu.Unlock()
		return Right{}, ErrRunNotFound
	}
	if run.Status != StatusSubmitted {
		e.mu.Unlock()
		return Right{}, ErrNotSubmitted
	}
	right, ok := e.rights[tenant][runID][memberRef]
	if !ok {
		e.mu.Unlock()
		return Right{}, ErrRightNotFound
	}
	if right.RedeemedKobo+amount > right.AccruedKobo {
		e.mu.Unlock()
		return Right{}, ErrOverRedeem
	}
	right.RedeemedKobo += amount
	e.rights[tenant][runID][memberRef] = right
	e.mu.Unlock()
	e.writeThroughRight(right)
	return right, nil
}

// Outstanding is the RBBRFA funded-ratio liability seam (Wave 15 Track A:
// its LiabilitySource consumes TotalOutstanding): the sum over the
// employer's SUBMITTED runs of each member's un-redeemed accrued balance.
// ok is false when the employer has NO submitted run at all, so the
// consumer fails closed honestly instead of treating "no valuation" as a
// zero liability.
func (e *Engine) Outstanding(tenant, employer string) (kobo money.Kobo, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, run := range e.runs[tenant] {
		if run.EmployerID != employer || run.Status != StatusSubmitted {
			continue
		}
		ok = true
		for _, right := range e.rights[tenant][id] {
			kobo += right.Remaining()
		}
	}
	return kobo, ok
}

// Run returns one run by id.
func (e *Engine) Run(tenant, runID string) (Run, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.runs[tenant][runID]
	return r, ok
}

// Runs lists the tenant's runs, oldest (lowest id) first.
func (e *Engine) Runs(tenant string) []Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Run, 0, len(e.runs[tenant]))
	for _, r := range e.runs[tenant] {
		out = append(out, r)
	}
	sortRunsByID(out)
	return out
}

// Rights lists a run's per-member rows ordered by member_ref.
func (e *Engine) Rights(tenant, runID string) []Right {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Right, 0, len(e.rights[tenant][runID]))
	for _, r := range e.rights[tenant][runID] {
		out = append(out, r)
	}
	sortRightsByRef(out)
	return out
}

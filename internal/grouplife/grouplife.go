// Package grouplife implements the PRA 2014 s.4(5) group life insurance
// policy register (FR-515 depth, Wave 12 Track B).
//
// Every employer must maintain a Group Life Insurance Policy (GLIP) for
// each employee with cover of at least 3x the employee's annual total
// emolument, with the premium paid at commencement. Evidence of the GLIP
// is also a hard input to PenCom Pension Clearance Certificate (PCC)
// eligibility. This engine is the durable register the platform lacked:
// employers register policies (auto-superseding the prior ACTIVE policy so
// history is retained), staff verify the certificate document, a daily
// sweep expires lapsed policies, and CoverageCheck answers the statutory
// 3x question against payroll emolument data — fail-closed when no payroll
// data exists (data_gap).
//
// Money is integer kobo (DA-03). The engine keeps fast in-memory maps and
// writes through to a Repo (internal/store.GroupLifeRepo, backed by
// db/migrations/0025_group_life.sql) on every mutation — best-effort,
// persist.OnError style, never fatal to the hot path; Restore rehydrates a
// tenant with DB-wins-per-policy semantics. A nil repo is a safe no-op
// (in-memory mode).
//
// Compliance effect: the engine itself never touches employer compliance
// state — ExpireSweep RETURNS the newly expired policies and the caller
// (the member-svc group-life-sweep job / the employer-portal read paths)
// applies the COMPLIANT→WATCH degradation and emits the audit/notification.
// DEFAULTING stays a manual staff decision: a lapsed group-life premium is
// not a missed remittance.
package grouplife

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

var (
	// ErrPolicyNotFound — no policy under the (tenant, id) pair.
	ErrPolicyNotFound = errors.New("grouplife: policy not found")
	// ErrInsurerRequired — insurer name and policy number are mandatory.
	ErrInsurerRequired = errors.New("grouplife: insurer name and policy number are required")
	// ErrBadDates — expires_on must be after starts_on.
	ErrBadDates = errors.New("grouplife: expires_on must be after starts_on")
	// ErrPremiumUnpaid — PRA s.4(5): the premium must be paid at
	// commencement, so a recorded premium of zero (or negative) rejects.
	ErrPremiumUnpaid = errors.New("grouplife: premium must be paid at commencement (premium_kobo > 0)")
	// ErrNotActive — only the ACTIVE policy can be verified, cancelled or
	// superseded; terminal policies are immutable history.
	ErrNotActive = errors.New("grouplife: policy is not ACTIVE")
	// ErrVerifierRequired — staff verification records who verified.
	ErrVerifierRequired = errors.New("grouplife: verifier identity is required")
)

// Status is the group-life policy lifecycle.
type Status string

const (
	// Active — the employer's live policy (at most one per employer).
	Active Status = "ACTIVE"
	// Expired — the daily sweep found the policy past expires_on.
	Expired Status = "EXPIRED"
	// Superseded — replaced by a newer ACTIVE policy (history retained).
	Superseded Status = "SUPERSEDED"
	// Cancelled — staff-cancelled (e.g. insurer withdrawal); terminal.
	Cancelled Status = "CANCELLED"
)

// Policy is one group life insurance policy record (PRA s.4(5)).
type Policy struct {
	TenantID         string     `json:"tenant_id"`
	ID               string     `json:"id"`
	EmployerID       string     `json:"employer_id"`
	InsurerName      string     `json:"insurer_name"`
	InsurerLicence   string     `json:"insurer_licence,omitempty"` // NAICOM licence no (free text)
	PolicyNumber     string     `json:"policy_number"`
	CoverageKobo     money.Kobo `json:"coverage_kobo"`
	PremiumKobo      money.Kobo `json:"premium_kobo"` // paid at commencement
	EmployeesCovered int        `json:"employees_covered"`
	StartsOn         time.Time  `json:"starts_on"`  // date-only (UTC midnight)
	ExpiresOn        time.Time  `json:"expires_on"` // date-only (UTC midnight)
	Status           Status     `json:"status"`
	SupersededBy     string     `json:"superseded_by,omitempty"`
	VerifiedBy       string     `json:"verified_by,omitempty"`
	VerifiedAt       *time.Time `json:"verified_at,omitempty"`
	EvidenceRef      string     `json:"evidence_ref,omitempty"` // blobstore doc id of the certificate
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// Current reports whether the policy is the live, unexpired cover for its
// employer at `at` (ACTIVE and not past expires_on). A policy is valid
// through its expires_on date and lapses the day after.
func (p Policy) Current(at time.Time) bool {
	return p.Status == Active && dayOf(at).Before(dayOf(p.ExpiresOn).AddDate(0, 0, 1))
}

// dayOf truncates a time to its UTC calendar day (all policy dates are
// date-only).
func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// CoverageResult is the outcome of the statutory 3x coverage check (PRA
// s.4(5)): cover of at least 3x the annual total emolument.
type CoverageResult struct {
	// Policy is the employer's current ACTIVE policy (nil when none is
	// registered); returned for context regardless of the outcome.
	Policy *Policy `json:"policy,omitempty"`
	// RequiredKobo is 3x the supplied annual total emolument (integer math,
	// saturating — never wrapping — on int64 overflow; see mulKobo3).
	RequiredKobo money.Kobo `json:"required_kobo"`
	// Covered is true only with a current, unexpired ACTIVE policy whose
	// coverage meets the required 3x amount.
	Covered bool `json:"covered"`
	// ShortfallKobo is required - coverage when the employer is not
	// covered (0 when covered); with no policy it equals RequiredKobo.
	ShortfallKobo money.Kobo `json:"shortfall_kobo"`
	// DataGap is true when no payroll emolument data exists (total <= 0):
	// the check then fails closed — covered=false, required_kobo=0 — rather
	// than treating an unknown emolument as covered.
	DataGap bool `json:"data_gap"`
}

// Repo is the durable store contract (db/migrations/0025_group_life.sql;
// the Postgres implementation is internal/store.GroupLifeRepo). All
// methods are ctx-first; a nil concrete repo is a safe no-op (platform
// nil-safe repo convention).
type Repo interface {
	// Save upserts one policy keyed (tenant, id).
	Save(ctx context.Context, p Policy) error
	// LoadAll lists a tenant's policies for boot restore, oldest first.
	LoadAll(ctx context.Context, tenantID string) ([]Policy, error)
}

// Engine is the group-life policy register. Write-through to the attached
// Repo on every mutation (best-effort — a repo failure is reported via
// persist.OnError, never fatal); Restore rehydrates per tenant, DB-wins.
type Engine struct {
	mu       sync.Mutex
	byTenant map[string]map[string]Policy // tenant -> id -> policy
	seq      map[string]int               // tenant -> id counter
	restored map[string]bool              // tenant -> Restore ran
	repo     Repo
}

// NewEngine returns an empty in-memory register (attach a Repo for
// durability).
func NewEngine() *Engine {
	return &Engine{
		byTenant: map[string]map[string]Policy{},
		seq:      map[string]int{},
		restored: map[string]bool{},
	}
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// disables persistence (in-memory mode).
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the member registry's
// SetRepo wiring in cmd/member-svc.
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// repoSnapshot returns the attached repo (nil when in-memory only).
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

// writeThrough persists one policy best-effort in the platform's
// persist.OnError style: a repo failure is reported, never fatal to the
// hot path. A nil repo is a no-op.
func (e *Engine) writeThrough(p Policy) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.Save(context.Background(), p); err != nil {
		persist.OnError(err)
	}
}

// RegisterPolicyInput carries the operator-supplied policy fields.
type RegisterPolicyInput struct {
	EmployerID       string
	InsurerName      string
	InsurerLicence   string // NAICOM licence no (free text)
	PolicyNumber     string
	CoverageKobo     money.Kobo
	PremiumKobo      money.Kobo // must be > 0 — premium paid at commencement
	EmployeesCovered int
	StartsOn         time.Time // date-only
	ExpiresOn        time.Time // date-only
	EvidenceRef      string    // blobstore doc id of the certificate
}

// RegisterPolicy registers a new ACTIVE policy for an employer. Exactly one
// policy is ACTIVE per employer: any existing ACTIVE policy is atomically
// SUPERSEDED by the new one (the supersession chain is retained for audit —
// one ACTIVE per employer is an engine invariant, not a DB unique index).
// Validation: insurer + policy number required, expires_on after
// starts_on, and — PRA s.4(5) — the premium paid at commencement
// (premium_kobo > 0). Returns the new policy plus the superseded one (nil
// when the employer had no active policy).
func (e *Engine) RegisterPolicy(tenant string, in RegisterPolicyInput) (Policy, *Policy, error) {
	tenant = strings.TrimSpace(tenant)
	in.EmployerID = strings.TrimSpace(in.EmployerID)
	if tenant == "" || in.EmployerID == "" {
		return Policy{}, nil, fmt.Errorf("%w: tenant and employer are required", ErrInsurerRequired)
	}
	if strings.TrimSpace(in.InsurerName) == "" || strings.TrimSpace(in.PolicyNumber) == "" {
		return Policy{}, nil, ErrInsurerRequired
	}
	starts, expires := dayOf(in.StartsOn), dayOf(in.ExpiresOn)
	if !expires.After(starts) {
		return Policy{}, nil, fmt.Errorf("%w (starts_on %s, expires_on %s)",
			ErrBadDates, starts.Format("2006-01-02"), expires.Format("2006-01-02"))
	}
	if in.PremiumKobo <= 0 {
		return Policy{}, nil, ErrPremiumUnpaid
	}
	if in.CoverageKobo < 0 {
		return Policy{}, nil, fmt.Errorf("grouplife: coverage_kobo must be >= 0")
	}
	if in.EmployeesCovered < 0 {
		return Policy{}, nil, fmt.Errorf("grouplife: employees_covered must be >= 0")
	}
	now := time.Now().UTC()

	e.mu.Lock()
	pols := e.byTenant[tenant]
	if pols == nil {
		pols = map[string]Policy{}
		e.byTenant[tenant] = pols
	}
	e.seq[tenant]++
	p := Policy{
		TenantID: tenant, ID: "glp-" + strconv.Itoa(e.seq[tenant]),
		EmployerID: in.EmployerID, InsurerName: strings.TrimSpace(in.InsurerName),
		InsurerLicence: strings.TrimSpace(in.InsurerLicence), PolicyNumber: strings.TrimSpace(in.PolicyNumber),
		CoverageKobo: in.CoverageKobo, PremiumKobo: in.PremiumKobo,
		EmployeesCovered: in.EmployeesCovered,
		StartsOn:         starts, ExpiresOn: expires,
		Status: Active, EvidenceRef: strings.TrimSpace(in.EvidenceRef),
		CreatedAt: now, UpdatedAt: now,
	}
	// Auto-supersede the employer's current ACTIVE policy (history retained).
	var superseded *Policy
	for id, old := range pols {
		if old.EmployerID == in.EmployerID && old.Status == Active {
			old.Status = Superseded
			old.SupersededBy = p.ID
			old.UpdatedAt = now
			pols[id] = old
			cp := old
			superseded = &cp
		}
	}
	pols[p.ID] = p
	e.mu.Unlock()

	if superseded != nil {
		e.writeThrough(*superseded)
	}
	e.writeThrough(p)
	return p, superseded, nil
}

// policy returns one policy by id.
func (e *Engine) policy(tenant, id string) (Policy, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.byTenant[tenant][id]
	return p, ok
}

// mutate applies fn to one ACTIVE policy under the lock and writes the
// result through. fn returns the updated policy.
func (e *Engine) mutate(tenant, id string, fn func(Policy) (Policy, error)) (Policy, error) {
	e.mu.Lock()
	pols := e.byTenant[tenant]
	p, ok := pols[id]
	if !ok {
		e.mu.Unlock()
		return Policy{}, ErrPolicyNotFound
	}
	if p.Status != Active {
		e.mu.Unlock()
		return p, fmt.Errorf("%w (status %s)", ErrNotActive, p.Status)
	}
	upd, err := fn(p)
	if err != nil {
		e.mu.Unlock()
		return p, err
	}
	upd.UpdatedAt = time.Now().UTC()
	pols[id] = upd
	e.mu.Unlock()
	e.writeThrough(upd)
	return upd, nil
}

// Verify records the staff verification of the certificate document
// (the ops check that the paper GLIP certificate matches the register).
// Only the ACTIVE policy can be verified; re-verification by a different
// verifier overwrites (latest verification wins, audit trail sits in the
// WORM audit chain at the route layer).
func (e *Engine) Verify(tenant, id, verifier string, at time.Time) (Policy, error) {
	verifier = strings.TrimSpace(verifier)
	if verifier == "" {
		return Policy{}, ErrVerifierRequired
	}
	return e.mutate(tenant, id, func(p Policy) (Policy, error) {
		p.VerifiedBy = verifier
		t := at.UTC()
		p.VerifiedAt = &t
		return p, nil
	})
}

// Cancel staff-cancels the ACTIVE policy (terminal CANCELLED) — e.g.
// insurer withdrawal. History is retained.
func (e *Engine) Cancel(tenant, id string) (Policy, error) {
	return e.mutate(tenant, id, func(p Policy) (Policy, error) {
		p.Status = Cancelled
		return p, nil
	})
}

// Current returns the employer's ACTIVE policy (found=false when none).
func (e *Engine) Current(tenant, employerID string) (Policy, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.byTenant[tenant] {
		if p.EmployerID == employerID && p.Status == Active {
			return p, true
		}
	}
	return Policy{}, false
}

// History lists the employer's policies newest-first (the register view:
// current policy plus the supersession/expiry chain).
func (e *Engine) History(tenant, employerID string) []Policy {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Policy
	for _, p := range e.byTenant[tenant] {
		if p.EmployerID == employerID {
			out = append(out, p)
		}
	}
	sortPolicies(out)
	return out
}

// sortPolicies orders newest-first by (created_at, id) — stable for the
// register view and deterministic in tests.
func sortPolicies(ps []Policy) {
	for i := 1; i < len(ps); i++ {
		for j := i; j > 0; j-- {
			a, b := ps[j-1], ps[j]
			if a.CreatedAt.After(b.CreatedAt) ||
				(a.CreatedAt.Equal(b.CreatedAt) && a.ID > b.ID) {
				break
			}
			ps[j-1], ps[j] = ps[j], ps[j-1]
		}
	}
}

// mulKobo3 computes 3x kobo with integer math, saturating at math.MaxInt64
// on overflow instead of wrapping negative (fail-closed: a wrapped
// negative "required" would make any employer look covered; saturation
// keeps required above any representable coverage so the check fails).
func mulKobo3(k money.Kobo) money.Kobo {
	if k > math.MaxInt64/3 {
		return money.Kobo(math.MaxInt64)
	}
	return k * 3
}

// CoverageCheck answers the statutory question: does the employer hold a
// current group-life policy covering at least 3x the annual total
// emolument (PRA s.4(5))? totalAnnualEmolumentsKobo comes from the payroll
// schedules (the caller aggregates; internal/store.GroupLifeRepo.
// AnnualEmolumentKobo is the Postgres source). Fail-closed: no payroll
// data (total <= 0) returns covered=false with a data_gap flag and
// required_kobo=0 — never a vacuous pass.
func (e *Engine) CoverageCheck(tenant, employerID string, totalAnnualEmolumentsKobo money.Kobo) CoverageResult {
	return e.CoverageCheckAsOf(tenant, employerID, totalAnnualEmolumentsKobo, time.Now().UTC())
}

// CoverageCheckAsOf is CoverageCheck at an explicit instant (tests, and
// callers checking cover at a future PCC assessment date).
func (e *Engine) CoverageCheckAsOf(tenant, employerID string, total money.Kobo, at time.Time) CoverageResult {
	res := CoverageResult{}
	if total <= 0 {
		// Honest fail-closed: without emolument data the 3x rule cannot be
		// evaluated, so the employer is NOT covered.
		res.DataGap = true
		if p, ok := e.Current(tenant, employerID); ok {
			res.Policy = &p
		}
		return res
	}
	res.RequiredKobo = mulKobo3(total)
	res.ShortfallKobo = res.RequiredKobo
	p, ok := e.Current(tenant, employerID)
	if !ok {
		return res
	}
	res.Policy = &p
	if p.Current(at) && p.CoverageKobo >= res.RequiredKobo {
		res.Covered = true
		res.ShortfallKobo = 0
		return res
	}
	if p.Current(at) {
		res.ShortfallKobo = res.RequiredKobo - p.CoverageKobo
	}
	return res
}

// Valid reports whether the employer holds a current (ACTIVE, unexpired)
// group-life policy right now — the boolean the PenCom PCC eligibility
// check consumes (see PolicyChecker for the cross-track seam). Valid is
// deliberately about the existence of live statutory cover; the staff
// certificate-verification state is carried on the policy itself.
func (e *Engine) Valid(tenant, employerID string) bool {
	return e.ValidAt(tenant, employerID, time.Now().UTC())
}

// ValidAt is Valid at an explicit instant.
func (e *Engine) ValidAt(tenant, employerID string, at time.Time) bool {
	p, ok := e.Current(tenant, employerID)
	return ok && p.Current(at)
}

// ExpireSweep marks every ACTIVE policy past its expires_on date (relative
// to asOf's calendar day) EXPIRED and returns the newly expired set —
// idempotent: a re-run transitions nothing twice and returns an empty
// list. The caller (member-svc group-life-sweep job) owns the compliance
// effect: for each returned policy it degrades the employer
// COMPLIANT→WATCH, mirrors the transition into the WORM audit chain, and
// notifies ops. DEFAULTING stays manual (a lapsed premium is not a missed
// remittance).
func (e *Engine) ExpireSweep(tenant string, asOf time.Time) []Policy {
	asDay := dayOf(asOf)
	e.mu.Lock()
	pols := e.byTenant[tenant]
	var expired []Policy
	for id, p := range pols {
		if p.Status != Active {
			continue
		}
		// Valid through expires_on; lapses the day after.
		if !dayOf(p.ExpiresOn).Before(asDay) {
			continue
		}
		p.Status = Expired
		p.UpdatedAt = time.Now().UTC()
		pols[id] = p
		expired = append(expired, p)
	}
	e.mu.Unlock()
	for _, p := range expired {
		e.writeThrough(p)
	}
	sortPolicies(expired)
	return expired
}

// RenewalDue lists ACTIVE policies expiring within withinDays of asOf
// (inclusive of the asOf day) — the renewal-notification window the
// sweep job also reports. withinDays <= 0 means "expires today or
// earlier-but-still-ACTIVE".
func (e *Engine) RenewalDue(tenant string, withinDays int, asOf time.Time) []Policy {
	asDay := dayOf(asOf)
	horizon := asDay.AddDate(0, 0, withinDays)
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Policy
	for _, p := range e.byTenant[tenant] {
		if p.Status != Active {
			continue
		}
		exp := dayOf(p.ExpiresOn)
		if exp.Before(asDay) || exp.After(horizon) {
			continue
		}
		out = append(out, p)
	}
	sortPolicies(out)
	return out
}

// PolicyChecker is the adapter the Wave-12 Track-A PCC flow consumes
// without either track importing the other: the lead wires
// grouplife.PolicyChecker{Engine: …} into the PCC checker seam behind an
// interface with this exact method signature.
//
//	GroupLifeValid(ctx context.Context, tenant, employerID string) bool
//
// It answers "does the employer hold current PRA s.4(5) group-life cover"
// (an ACTIVE, unexpired policy). Nil-safe: a zero PolicyChecker reports
// not-valid (fail-closed for PCC eligibility). ctx is accepted for the
// seam contract; the in-memory engine needs no I/O.
type PolicyChecker struct{ Engine *Engine }

// GroupLifeValid implements the PCC seam (see PolicyChecker docs).
func (c PolicyChecker) GroupLifeValid(ctx context.Context, tenant, employerID string) bool {
	_ = ctx
	if c.Engine == nil {
		return false
	}
	return c.Engine.Valid(tenant, employerID)
}

// Compile-time assertion of the PCC seam shape the lead wires against.
var _ interface {
	GroupLifeValid(ctx context.Context, tenant, employerID string) bool
} = PolicyChecker{}

// Restore rehydrates the tenant's policies from the durable repo at boot
// with DB-wins-per-policy semantics: rows the DB holds replace any
// in-memory entry under the same id (including terminal transitions the
// sweep wrote from another replica), while in-memory entries the DB does
// not know are kept untouched. Idempotent per tenant. A nil repo is a
// no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	rows, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	pols := e.byTenant[tenant]
	if pols == nil {
		pols = map[string]Policy{}
		e.byTenant[tenant] = pols
	}
	for _, p := range rows {
		pols[p.ID] = p
		// Keep the id counter ahead of any restored glp-<n> id so a
		// post-restore registration never collides.
		if n, cerr := strconv.Atoi(strings.TrimPrefix(p.ID, "glp-")); cerr == nil && n > e.seq[tenant] {
			e.seq[tenant] = n
		}
	}
	e.restored[tenant] = true
	return nil
}

// Restored reports whether Restore has run for the tenant (lazy per-tenant
// rehydration in the services).
func (e *Engine) Restored(tenant string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restored[tenant]
}

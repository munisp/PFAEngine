// Package autopay implements Wave 13 Track D (C1 funded-account
// activation): standing micro-debit plans — a member opts into an
// automatic recurring PPP/VC contribution (₦100 daily / ₦500 weekly
// style: amount + frequency + rail) that a scheduler-driven job
// (POST /api/v1/jobs/autopay-run) executes by creating one instant
// top-up per due run through the existing instant-rail seam
// (internal/vendors; idempotent ref autopay:{plan}|{yyyymmdd}).
//
// Context: only ~7.6% of PPP/micro-pension RSAs are FUNDED; PenCom +
// operators committed to 3M new funded RSAs by 2027. Small, frequent,
// automated debits are the primary activation lever for informal-sector
// savers.
//
// The engine owns the mandate lifecycle (ACTIVE / PAUSED / CANCELLED),
// the schedule math (next_run_on per frequency), and the run ledger
// (one row per plan + due date — the idempotency anchor for the rail
// instruction). Settlement rides the Wave-10 instant-rail webhook +
// recon fallback into the instant top-up store; the job reconciles
// INITIATED runs against that store on each tick (MarkSettled /
// MarkFailed).
//
// Failure policy (documented): a FAILED run increments the plan's
// consecutive fail_count, and 3 consecutive failures AUTO-PAUSE the
// plan (a standing debit that keeps failing is almost always a dead
// instrument; pausing stops the daily failure noise and surfaces the
// plan for member/staff action — Resume re-arms it). Failures that are
// the PLATFORM's fault, not the member's instrument — the rail being
// unconfigured (RAIL_UNCONFIGURED) — are recorded FAILED but do NOT
// count toward the auto-pause threshold.
//
// Missed days are SKIPPED, never caught up: AdvanceNextRun moves the
// schedule to the next occurrence strictly after the run day, so a plan
// paused for a month does not debit 30 times on resume.
//
// Money is integer kobo (DA-03). The engine keeps fast in-memory maps
// and writes through to a Repo (internal/store.AutopayRepo, backed by
// db/migrations/0029_autopay.sql) on every mutation — best-effort,
// persist.OnError style, never fatal to the hot path; Restore rehydrates
// a tenant with DB-wins-per-plan semantics. A nil repo is a safe no-op
// (in-memory mode).
package autopay

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

var (
	// ErrPlanNotFound — no plan under the (tenant, id) pair.
	ErrPlanNotFound = errors.New("autopay: plan not found")
	// ErrAmountBelowMinimum — the mandate amount is under the ₦100 floor
	// (below this, per-debit rail fees eat the contribution).
	ErrAmountBelowMinimum = errors.New("autopay: amount must be at least ₦100 (10000 kobo)")
	// ErrBadFrequency — frequency must be DAILY | WEEKLY | MONTHLY.
	ErrBadFrequency = errors.New("autopay: frequency must be DAILY, WEEKLY or MONTHLY")
	// ErrBadWeekday — WEEKLY plans require weekday 0-6 (Sunday=0).
	ErrBadWeekday = errors.New("autopay: WEEKLY plans require weekday 0-6 (Sunday=0)")
	// ErrBadMonthday — MONTHLY plans require monthday 1-31.
	ErrBadMonthday = errors.New("autopay: MONTHLY plans require monthday 1-31")
	// ErrMemberRequired — the mandate must name a member and a rail.
	ErrMemberRequired = errors.New("autopay: member_id and rail are required")
	// ErrTerminal — CANCELLED plans are immutable history.
	ErrTerminal = errors.New("autopay: plan is CANCELLED (terminal)")
	// ErrRunConflict — the run already sits in the opposite terminal
	// state (a settlement can never silently flip a FAILED run).
	ErrRunConflict = errors.New("autopay: run already in a conflicting terminal state")
	// ErrRunNotFound — no run under (tenant, plan, run_on).
	ErrRunNotFound = errors.New("autopay: run not found")
)

const (
	// MinAmountKobo is the ₦100 mandate floor (10000 kobo).
	MinAmountKobo = money.Kobo(10_000)
	// MaxConsecutiveFailures is the auto-pause threshold: this many
	// consecutive debit failures PAUSE the plan (see package docs).
	MaxConsecutiveFailures = 3
)

// Frequency is the debit cadence.
type Frequency string

const (
	// Daily — every calendar day (₦100-daily style micro-debits).
	Daily Frequency = "DAILY"
	// Weekly — every week on Plan.Weekday (₦500-weekly style).
	Weekly Frequency = "WEEKLY"
	// Monthly — every month on Plan.Monthday (clamped to the month
	// length: a 31st mandate debits on the 28th/29th in February).
	Monthly Frequency = "MONTHLY"
)

// PlanStatus is the mandate lifecycle.
type PlanStatus string

const (
	// Active — the scheduler debits the plan when due.
	Active PlanStatus = "ACTIVE"
	// Paused — member/staff suspended, or auto-paused after
	// MaxConsecutiveFailures debit failures; Resume re-arms.
	Paused PlanStatus = "PAUSED"
	// Cancelled — terminal; the mandate is retained as history.
	Cancelled PlanStatus = "CANCELLED"
)

// RunStatus is one execution's lifecycle.
type RunStatus string

const (
	// RunInitiated — the instant top-up was issued; awaiting settlement
	// (Wave-10 webhook or the recon fallback).
	RunInitiated RunStatus = "INITIATED"
	// RunSettled — the collection confirmed and the member-RSA credit
	// posted on the instant settlement path.
	RunSettled RunStatus = "SETTLED"
	// RunFailed — the debit failed (rail initiation error, settlement
	// failure, or RAIL_UNCONFIGURED — the latter does not count toward
	// the auto-pause threshold).
	RunFailed RunStatus = "FAILED"
)

// Plan is one standing micro-debit mandate.
type Plan struct {
	TenantID   string     `json:"tenant_id"`
	ID         string     `json:"id"`
	MemberID   string     `json:"member_id"`
	AmountKobo money.Kobo `json:"amount_kobo"`
	Frequency  Frequency  `json:"frequency"`
	// Weekday (0-6, Sunday=0) is set on WEEKLY plans only; Monthday
	// (1-31) on MONTHLY plans only. Pointers keep NULL semantics.
	Weekday  *int `json:"weekday,omitempty"`
	Monthday *int `json:"monthday,omitempty"`
	// Rail is the instant collection rail (paystack | opay | nip);
	// RailRef is the saved-instrument reference (token/authorization
	// ref) the rail adapter may debit without member interaction; '' =
	// none (the member completes the instruction per run).
	Rail    string     `json:"rail"`
	RailRef string     `json:"rail_ref,omitempty"`
	Status  PlanStatus `json:"status"`
	// NextRunOn is the next scheduled debit date (UTC calendar day).
	NextRunOn time.Time  `json:"next_run_on"`
	LastRunAt *time.Time `json:"last_run_at,omitempty"`
	// FailCount counts CONSECUTIVE debit failures; a settlement resets
	// it to 0 and MaxConsecutiveFailures auto-pauses the plan.
	FailCount int       `json:"fail_count"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Run is one execution record per (plan, due date) — the idempotency
// and audit anchor for the rail instruction.
type Run struct {
	TenantID string    `json:"tenant_id"`
	PlanID   string    `json:"plan_id"`
	RunOn    time.Time `json:"run_on"` // the due date (UTC calendar day)
	Status   RunStatus `json:"status"`
	// InstantRef is the instant top-up reference this run created:
	// autopay:{planID}|{yyyymmdd} — globally unique (plan ids are
	// engine-global), so it is the webhook/recon anchor end-to-end.
	InstantRef    string     `json:"instant_ref"`
	AmountKobo    money.Kobo `json:"amount_kobo"`
	FailureReason string     `json:"failure_reason,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// RunRef derives the deterministic instant top-up reference for one
// plan + due date: autopay:{planID}|{yyyymmdd}.
func RunRef(planID string, runOn time.Time) string {
	return "autopay:" + planID + "|" + runOn.Format("20060102")
}

// Repo is the durable store contract (db/migrations/0029_autopay.sql;
// the Postgres implementation is internal/store.AutopayRepo). All
// methods are ctx-first; a nil concrete repo is a safe no-op (platform
// nil-safe repo convention).
type Repo interface {
	// SavePlan upserts one plan keyed (tenant, id).
	SavePlan(ctx context.Context, p Plan) error
	// SaveRun upserts one run keyed (tenant, plan, run_on).
	SaveRun(ctx context.Context, r Run) error
	// LoadAll lists a tenant's plans and runs for boot restore.
	LoadAll(ctx context.Context, tenantID string) ([]Plan, []Run, error)
}

// Engine is the standing-debit mandate register. Write-through to the
// attached Repo on every mutation (best-effort — a repo failure is
// reported via persist.OnError, never fatal); Restore rehydrates per
// tenant, DB-wins.
type Engine struct {
	mu       sync.Mutex
	plans    map[string]map[string]Plan // tenant -> id -> plan
	runs     map[string]map[string]Run  // tenant -> plan|yyyymmdd -> run
	seq      int                        // global plan id counter (refs embed the id cross-tenant)
	restored map[string]bool
	repo     Repo
}

// NewEngine returns an empty in-memory engine (attach a Repo for
// durability).
func NewEngine() *Engine {
	return &Engine{
		plans:    map[string]map[string]Plan{},
		runs:     map[string]map[string]Run{},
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

// writeThroughPlan / writeThroughRun persist one record best-effort in
// the platform's persist.OnError style: a repo failure is reported,
// never fatal to the hot path. A nil repo is a no-op.
func (e *Engine) writeThroughPlan(p Plan) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.SavePlan(context.Background(), p); err != nil {
		persist.OnError(err)
	}
}

func (e *Engine) writeThroughRun(r Run) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.SaveRun(context.Background(), r); err != nil {
		persist.OnError(err)
	}
}

// dayOf truncates a time to its UTC calendar day (all schedule dates
// are date-only).
func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// daysIn returns the length of (year, month)'s month.
func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// NextRunAfter computes the first scheduled run date STRICTLY AFTER
// from (a calendar day). Daily: tomorrow. Weekly: the next matching
// weekday (same-day rolls to next week). Monthly: the next monthday
// occurrence, clamped to the month length so a 31st mandate still runs
// in February (on the 28th/29th) instead of drifting into March.
func NextRunAfter(freq Frequency, weekday, monthday *int, from time.Time) time.Time {
	from = dayOf(from)
	switch freq {
	case Daily:
		return from.AddDate(0, 0, 1)
	case Weekly:
		wd := 0
		if weekday != nil {
			wd = *weekday
		}
		delta := (wd - int(from.Weekday()) + 7) % 7
		if delta == 0 {
			delta = 7 // strictly after: today's match rolls a week forward
		}
		return from.AddDate(0, 0, delta)
	case Monthly:
		md := 1
		if monthday != nil {
			md = *monthday
		}
		y, m, _ := from.Date()
		cand := time.Date(y, m, minInt(md, daysIn(y, m)), 0, 0, 0, 0, time.UTC)
		if !cand.After(from) {
			// Roll to the NEXT CALENDAR month via the month anchor —
			// AddDate(0,1,0) from Jan 31 would normalize to Mar 3.
			y, m, _ = time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC).Date()
			cand = time.Date(y, m, minInt(md, daysIn(y, m)), 0, 0, 0, 0, time.UTC)
		}
		return cand
	}
	return from.AddDate(0, 0, 1)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// CreatePlanInput carries the member/staff-supplied mandate fields.
type CreatePlanInput struct {
	MemberID   string
	AmountKobo money.Kobo
	Frequency  Frequency
	Weekday    *int // required on WEEKLY
	Monthday   *int // required on MONTHLY
	Rail       string
	RailRef    string // saved-instrument ref; '' = none
}

// validate checks the mandate fields (amount floor, frequency fields).
func (in CreatePlanInput) validate() error {
	if strings.TrimSpace(in.MemberID) == "" || strings.TrimSpace(in.Rail) == "" {
		return ErrMemberRequired
	}
	if in.AmountKobo < MinAmountKobo {
		return fmt.Errorf("%w (got %d kobo)", ErrAmountBelowMinimum, int64(in.AmountKobo))
	}
	switch in.Frequency {
	case Daily:
		// weekday/monthday are ignored on DAILY.
	case Weekly:
		if in.Weekday == nil || *in.Weekday < 0 || *in.Weekday > 6 {
			return ErrBadWeekday
		}
	case Monthly:
		if in.Monthday == nil || *in.Monthday < 1 || *in.Monthday > 31 {
			return ErrBadMonthday
		}
	default:
		return ErrBadFrequency
	}
	return nil
}

// CreatePlan registers a new ACTIVE mandate. The first run is the next
// schedule occurrence strictly after today (a DAILY plan created today
// first debits tomorrow). Plan ids are engine-global (ap-<n>) so the
// instant reference autopay:{plan}|{yyyymmdd} can never collide across
// tenants on the shared rail/webhook seams.
func (e *Engine) CreatePlan(tenant string, in CreatePlanInput, now time.Time) (Plan, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return Plan{}, ErrMemberRequired
	}
	if err := in.validate(); err != nil {
		return Plan{}, err
	}
	now = now.UTC()
	e.mu.Lock()
	plans := e.plans[tenant]
	if plans == nil {
		plans = map[string]Plan{}
		e.plans[tenant] = plans
	}
	e.seq++
	p := Plan{
		TenantID: tenant, ID: "ap-" + strconv.Itoa(e.seq),
		MemberID: strings.TrimSpace(in.MemberID), AmountKobo: in.AmountKobo,
		Frequency: in.Frequency, Weekday: in.Weekday, Monthday: in.Monthday,
		Rail: strings.TrimSpace(in.Rail), RailRef: strings.TrimSpace(in.RailRef),
		Status: Active, NextRunOn: NextRunAfter(in.Frequency, in.Weekday, in.Monthday, now),
		CreatedAt: now, UpdatedAt: now,
	}
	plans[p.ID] = p
	e.mu.Unlock()
	e.writeThroughPlan(p)
	return p, nil
}

// Plan returns one plan by id (found=false when absent).
func (e *Engine) Plan(tenant, id string) (Plan, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.plans[tenant][id]
	return p, ok
}

// Plans lists a member's mandates oldest-first (the self-service view).
func (e *Engine) Plans(tenant, memberID string) []Plan {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Plan
	for _, p := range e.plans[tenant] {
		if p.MemberID == memberID {
			out = append(out, p)
		}
	}
	sortPlans(out)
	return out
}

// sortPlans orders oldest-first by (created_at, id) — deterministic for
// the self-service view and the job scans.
func sortPlans(ps []Plan) {
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.ID < b.ID
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
}

// mutatePlan applies fn to one plan under the lock and writes the
// result through. fn returns the updated plan.
func (e *Engine) mutatePlan(tenant, id string, fn func(Plan) (Plan, error)) (Plan, error) {
	e.mu.Lock()
	plans := e.plans[tenant]
	p, ok := plans[id]
	if !ok {
		e.mu.Unlock()
		return Plan{}, ErrPlanNotFound
	}
	upd, err := fn(p)
	if err != nil {
		e.mu.Unlock()
		return p, err
	}
	upd.UpdatedAt = time.Now().UTC()
	plans[id] = upd
	e.mu.Unlock()
	e.writeThroughPlan(upd)
	return upd, nil
}

// Pause suspends an ACTIVE plan (member or staff). Idempotent: pausing a
// PAUSED plan is a no-op returning the plan unchanged.
func (e *Engine) Pause(tenant, id string) (Plan, error) {
	return e.mutatePlan(tenant, id, func(p Plan) (Plan, error) {
		if p.Status == Cancelled {
			return p, ErrTerminal
		}
		if p.Status == Active {
			p.Status = Paused
		}
		return p, nil
	})
}

// Resume re-arms a PAUSED plan. The schedule is NOT caught up: if
// next_run_on fell behind while paused, it moves to the next occurrence
// strictly after today (missed days are skipped — a month paused does
// not debit 30 times). Resuming an ACTIVE plan is a no-op; CANCELLED is
// terminal.
func (e *Engine) Resume(tenant, id string, now time.Time) (Plan, error) {
	return e.mutatePlan(tenant, id, func(p Plan) (Plan, error) {
		if p.Status == Cancelled {
			return p, ErrTerminal
		}
		if p.Status == Paused {
			p.Status = Active
			p.FailCount = 0 // fresh start for the auto-pause counter
			if dayOf(p.NextRunOn).Before(dayOf(now)) {
				p.NextRunOn = NextRunAfter(p.Frequency, p.Weekday, p.Monthday, now)
			}
		}
		return p, nil
	})
}

// Cancel terminates the mandate (terminal CANCELLED; history retained).
// Idempotent: cancelling a CANCELLED plan is a no-op.
func (e *Engine) Cancel(tenant, id string) (Plan, error) {
	return e.mutatePlan(tenant, id, func(p Plan) (Plan, error) {
		if p.Status != Cancelled {
			p.Status = Cancelled
		}
		return p, nil
	})
}

// DuePlans lists ACTIVE plans whose next_run_on is on or before asOf's
// calendar day, oldest-scheduled first — the daily job's work list.
func (e *Engine) DuePlans(tenant string, asOf time.Time) []Plan {
	day := dayOf(asOf)
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Plan
	for _, p := range e.plans[tenant] {
		if p.Status == Active && !dayOf(p.NextRunOn).After(day) {
			out = append(out, p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.NextRunOn.Equal(b.NextRunOn) {
			return a.ID < b.ID
		}
		return a.NextRunOn.Before(b.NextRunOn)
	})
	return out
}

// runKey indexes the run ledger by plan + due date.
func runKey(planID string, runOn time.Time) string {
	return planID + "|" + dayOf(runOn).Format("20060102")
}

// RecordRun creates the INITIATED execution record for one plan + due
// date. Idempotent: a second call for the same (plan, run_on) returns
// the existing run with created=false and never re-records — the PK
// (tenant, plan, run_on) plus the unique instant_ref are the
// double-debit guard on job re-runs.
func (e *Engine) RecordRun(tenant, planID string, runOn time.Time, amount money.Kobo) (Run, bool, error) {
	runOn = dayOf(runOn)
	ref := RunRef(planID, runOn)
	e.mu.Lock()
	runs := e.runs[tenant]
	if runs == nil {
		runs = map[string]Run{}
		e.runs[tenant] = runs
	}
	key := runKey(planID, runOn)
	if existing, ok := runs[key]; ok {
		e.mu.Unlock()
		return existing, false, nil
	}
	r := Run{
		TenantID: tenant, PlanID: planID, RunOn: runOn,
		Status: RunInitiated, InstantRef: ref, AmountKobo: amount,
		CreatedAt: time.Now().UTC(),
	}
	runs[key] = r
	e.mu.Unlock()
	e.writeThroughRun(r)
	return r, true, nil
}

// Run returns one run by plan + due date (found=false when absent).
func (e *Engine) Run(tenant, planID string, runOn time.Time) (Run, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.runs[tenant][runKey(planID, runOn)]
	return r, ok
}

// RunsByStatus lists a tenant's runs in one status (the job's
// INITIATED-run reconciliation scan), oldest first.
func (e *Engine) RunsByStatus(tenant string, status RunStatus) []Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Run
	for _, r := range e.runs[tenant] {
		if r.Status == status {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.InstantRef < b.InstantRef
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	return out
}

// mutateRun applies fn to one run under the lock (also handing fn the
// plan so settlement side effects — fail_count, last_run_at — update
// atomically) and writes both records through.
func (e *Engine) mutateRun(tenant, planID string, runOn time.Time, fn func(Run, Plan) (Run, Plan, error)) (Run, Plan, error) {
	key := runKey(planID, runOn)
	e.mu.Lock()
	r, ok := e.runs[tenant][key]
	if !ok {
		e.mu.Unlock()
		return Run{}, Plan{}, ErrRunNotFound
	}
	p, pok := e.plans[tenant][planID]
	if !pok {
		e.mu.Unlock()
		return Run{}, Plan{}, ErrPlanNotFound
	}
	ru, pu, err := fn(r, p)
	if err != nil {
		e.mu.Unlock()
		return r, p, err
	}
	e.runs[tenant][key] = ru
	e.plans[tenant][planID] = pu
	e.mu.Unlock()
	e.writeThroughRun(ru)
	e.writeThroughPlan(pu)
	return ru, pu, nil
}

// MarkSettled transitions an INITIATED run to SETTLED when the instant
// settlement path (Wave-10 webhook / recon fallback) confirmed the
// collection. The plan's consecutive fail_count resets and last_run_at
// advances. Idempotent: an already-SETTLED run is a no-op; a FAILED run
// is a conflict and never silently flips.
func (e *Engine) MarkSettled(tenant, planID string, runOn, at time.Time) (Run, Plan, error) {
	return e.mutateRun(tenant, planID, runOn, func(r Run, p Plan) (Run, Plan, error) {
		switch r.Status {
		case RunSettled:
			return r, p, nil // idempotent replay
		case RunFailed:
			return r, p, ErrRunConflict
		}
		r.Status = RunSettled
		r.FailureReason = ""
		p.FailCount = 0
		at = at.UTC()
		p.LastRunAt = &at
		return r, p, nil
	})
}

// MarkFailed transitions an INITIATED run to FAILED with the rail's
// reason. When countTowardPause is true the plan's consecutive
// fail_count increments and — at MaxConsecutiveFailures — the plan
// AUTO-PAUSES (see package docs). RAIL_UNCONFIGURED failures pass
// countTowardPause=false: a platform-side missing credential must never
// pause the member's mandate. Idempotent: an already-FAILED run with
// the same outcome is a no-op; a SETTLED run is a conflict.
func (e *Engine) MarkFailed(tenant, planID string, runOn, at time.Time, reason string, countTowardPause bool) (Run, Plan, error) {
	return e.mutateRun(tenant, planID, runOn, func(r Run, p Plan) (Run, Plan, error) {
		switch r.Status {
		case RunSettled:
			return r, p, ErrRunConflict
		case RunFailed:
			return r, p, nil // idempotent replay; fail_count already moved
		}
		r.Status = RunFailed
		r.FailureReason = reason
		if countTowardPause {
			p.FailCount++
			if p.FailCount >= MaxConsecutiveFailures && p.Status == Active {
				p.Status = Paused
			}
		}
		return r, p, nil
	})
}

// AdvanceNextRun moves a plan's schedule to the next occurrence
// strictly after asOf's calendar day. The job calls this after
// recording a run: a normal daily plan advances tomorrow, a weekly plan
// to next week's weekday — and a plan whose schedule lagged while
// paused/lapsed skips the missed days instead of catching them up.
func (e *Engine) AdvanceNextRun(tenant, id string, asOf time.Time) (Plan, error) {
	return e.mutatePlan(tenant, id, func(p Plan) (Plan, error) {
		p.NextRunOn = NextRunAfter(p.Frequency, p.Weekday, p.Monthday, asOf)
		return p, nil
	})
}

// Restore rehydrates the tenant's plans and runs from the durable repo
// at boot with DB-wins-per-record semantics: rows the DB holds replace
// any in-memory entry under the same key, while in-memory entries the
// DB does not know are kept untouched. Idempotent per tenant; the
// global plan-id counter advances past any restored id so a
// post-restore CreatePlan never collides. A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	plans, runs, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	pm := e.plans[tenant]
	if pm == nil {
		pm = map[string]Plan{}
		e.plans[tenant] = pm
	}
	for _, p := range plans {
		pm[p.ID] = p
		if n, cerr := strconv.Atoi(strings.TrimPrefix(p.ID, "ap-")); cerr == nil && n > e.seq {
			e.seq = n
		}
	}
	rm := e.runs[tenant]
	if rm == nil {
		rm = map[string]Run{}
		e.runs[tenant] = rm
	}
	for _, r := range runs {
		rm[runKey(r.PlanID, r.RunOn)] = r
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

package annuity

// engine.go — Wave 13 Track F (C3 retirement-income marketplace): the
// shared engine state for (a) the annuity quote register + member-facing
// comparison (marketplace.go) and (b) the programmed-withdrawal autopay
// payout schedules (schedule.go).
//
// The engine keeps fast in-memory maps and writes through to a Repo
// (internal/store.AnnuityRepo, backed by db/migrations/0031_annuity.sql)
// on every mutation — best-effort, persist.OnError style, never fatal to
// the hot path; Restore rehydrates a tenant with DB-wins-per-record
// semantics. A nil repo is a safe no-op (in-memory mode).
//
// Money is integer kobo (DA-03). This package is self-contained: it
// MIRRORS (never imports) the autopay engine's lifecycle conventions
// (ACTIVE/PAUSED/CANCELLED, auto-pause at 3 consecutive failures,
// missed days skipped never caught up) because the payout direction is
// the opposite — Track D collects money in, Track F pays drawdown out.

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/munisp/pfaengine/internal/persist"
)

// Repo is the durable write-through contract (implemented by
// internal/store.AnnuityRepo). All methods are best-effort from the
// engine's point of view: failures are reported via persist.OnError,
// never fatal to the hot path. LoadAll feeds Restore (boot/lazy
// rehydration, DB-wins per record).
type Repo interface {
	SaveQuote(ctx context.Context, q AnnuityQuote) error
	SaveSchedule(ctx context.Context, s Schedule) error
	SaveRun(ctx context.Context, r ScheduleRun) error
	LoadAll(ctx context.Context, tenantID string) (quotes []AnnuityQuote, schedules []Schedule, runs []ScheduleRun, err error)
}

// Engine is the in-memory register for annuity quotes and withdrawal
// schedules. Safe for concurrent use.
type Engine struct {
	mu        sync.Mutex
	quotes    map[string]map[string]AnnuityQuote // tenant → id → quote
	schedules map[string]map[string]Schedule     // tenant → id → schedule
	runs      map[string]map[string]ScheduleRun  // tenant → runKey → run
	quoteSeq  int
	schedSeq  int
	restored  map[string]bool
	repo      Repo
}

// NewEngine returns an empty engine (in-memory until AttachRepo).
func NewEngine() *Engine {
	return &Engine{
		quotes:    map[string]map[string]AnnuityQuote{},
		schedules: map[string]map[string]Schedule{},
		runs:      map[string]map[string]ScheduleRun{},
		restored:  map[string]bool{},
	}
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// keeps the engine in-memory only.
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the other engines.
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// repoSnapshot returns the attached repo without holding the lock.
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

func (e *Engine) writeThroughQuote(q AnnuityQuote) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveQuote(context.Background(), q); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeThroughSchedule(s Schedule) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveSchedule(context.Background(), s); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeThroughRun(r ScheduleRun) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveRun(context.Background(), r); err != nil {
			persist.OnError(err)
		}
	}
}

// Restore rehydrates the tenant's quotes, schedules and runs from the
// durable repo with DB-wins-per-record semantics: rows the DB holds
// replace any in-memory entry under the same key, while in-memory
// entries the DB does not know are kept untouched. Idempotent per
// tenant; the id counters advance past any restored id so a
// post-restore create never collides. A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	quotes, schedules, runs, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	qm := e.quotes[tenant]
	if qm == nil {
		qm = map[string]AnnuityQuote{}
		e.quotes[tenant] = qm
	}
	for _, q := range quotes {
		qm[q.ID] = q
		if n, cerr := strconv.Atoi(strings.TrimPrefix(q.ID, "aq-")); cerr == nil && n > e.quoteSeq {
			e.quoteSeq = n
		}
	}
	sm := e.schedules[tenant]
	if sm == nil {
		sm = map[string]Schedule{}
		e.schedules[tenant] = sm
	}
	for _, s := range schedules {
		sm[s.ID] = s
		if n, cerr := strconv.Atoi(strings.TrimPrefix(s.ID, "ws-")); cerr == nil && n > e.schedSeq {
			e.schedSeq = n
		}
	}
	rm := e.runs[tenant]
	if rm == nil {
		rm = map[string]ScheduleRun{}
		e.runs[tenant] = rm
	}
	for _, r := range runs {
		rm[runKey(r.ScheduleID, r.RunOn)] = r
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

package coop

// persist.go — the durable write-through contract + boot restore
// (NFR-10), mirroring the platform's engine conventions
// (internal/accrued, internal/agents). The engine keeps its fast
// in-memory maps and writes through to the Repo on every mutation —
// best-effort, persist.OnError style, never fatal to the hot path.
// Restore rehydrates a tenant with DB-wins-per-record semantics; a nil
// repo is a safe no-op (in-memory mode). The concrete Postgres
// implementation is internal/store.CoopRepo (db/migrations/0045_coop_unions.sql).

import (
	"context"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/persist"
)

// Repo is the durable write-through contract, implemented by
// internal/store.CoopRepo. Failures are reported via persist.OnError,
// never fatal to the hot path. Load* feeds Restore (boot/lazy
// rehydration, DB-wins per record).
type Repo interface {
	// SaveUnion upserts one union (status transitions are mutable).
	SaveUnion(ctx context.Context, u Union) error
	// LoadUnions lists a tenant's unions for boot restore.
	LoadUnions(ctx context.Context, tenantID string) ([]Union, error)
	// SaveMember upserts one roster member (status transitions are
	// mutable).
	SaveMember(ctx context.Context, m Member) error
	// LoadMembers lists a tenant's roster for boot restore.
	LoadMembers(ctx context.Context, tenantID string) ([]Member, error)
	// SaveRun appends one WORM debit run; a repeat write under the same
	// (tenant, union, member, week) key is a no-op (ON CONFLICT DO
	// NOTHING — the WORM table never updates).
	SaveRun(ctx context.Context, r DebitRun) error
	// LoadRuns lists a tenant's debit runs for boot restore.
	LoadRuns(ctx context.Context, tenantID string) ([]DebitRun, error)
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

// repoSnapshot returns the attached repo without holding the lock during
// the write itself.
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

func (e *Engine) writeThroughUnion(u Union) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveUnion(context.Background(), u); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeThroughMember(m Member) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveMember(context.Background(), m); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeThroughRun(r DebitRun) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveRun(context.Background(), r); err != nil {
			persist.OnError(err)
		}
	}
}

// Restore rehydrates the tenant's unions, roster and debit runs from the
// durable repo with DB-wins-per-record semantics: rows the DB holds
// replace any in-memory entry under the same key, while in-memory entries
// the DB does not know are kept untouched. Idempotent per tenant; the id
// counter advances past any restored union id so a post-restore create
// never collides. A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	unions, err := repo.LoadUnions(ctx, tenant)
	if err != nil {
		return err
	}
	members, err := repo.LoadMembers(ctx, tenant)
	if err != nil {
		return err
	}
	runs, err := repo.LoadRuns(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	um := e.unions[tenant]
	if um == nil {
		um = map[string]Union{}
		e.unions[tenant] = um
	}
	for _, u := range unions {
		um[u.ID] = u
		if n, cerr := strconv.Atoi(strings.TrimPrefix(u.ID, "cu-")); cerr == nil && n > e.seq {
			e.seq = n
		}
	}
	tm := e.members[tenant]
	if tm == nil {
		tm = map[string]map[string]Member{}
		e.members[tenant] = tm
	}
	for _, m := range members {
		rm := tm[m.UnionID]
		if rm == nil {
			rm = map[string]Member{}
			tm[m.UnionID] = rm
		}
		rm[m.MemberRef] = m
	}
	rm := e.runs[tenant]
	if rm == nil {
		rm = map[string]DebitRun{}
		e.runs[tenant] = rm
	}
	for _, r := range runs {
		rm[r.LedgerRef] = r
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

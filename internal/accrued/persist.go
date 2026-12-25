package accrued

// persist.go — the durable write-through contract + boot restore
// (NFR-10), mirroring the platform's engine conventions
// (internal/annuity). The engine keeps its fast in-memory maps and writes
// through to the Repo on every mutation — best-effort, persist.OnError
// style, never fatal to the hot path. Restore rehydrates a tenant with
// DB-wins-per-record semantics; a nil repo is a safe no-op (in-memory
// mode).

import (
	"context"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/persist"
)

// Repo is the durable write-through contract, implemented by
// internal/store.AccruedRepo (db/migrations/0034_accrued.sql). Failures
// are reported via persist.OnError, never fatal to the hot path. LoadAll
// feeds Restore (boot/lazy rehydration, DB-wins per record).
type Repo interface {
	SaveRun(ctx context.Context, r Run) error
	SaveRight(ctx context.Context, r Right) error
	LoadAll(ctx context.Context, tenantID string) (runs []Run, rights []Right, err error)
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

func (e *Engine) writeThroughRun(r Run) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveRun(context.Background(), r); err != nil {
			persist.OnError(err)
		}
	}
}

func (e *Engine) writeThroughRight(r Right) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.SaveRight(context.Background(), r); err != nil {
			persist.OnError(err)
		}
	}
}

// Restore rehydrates the tenant's runs and rights from the durable repo
// with DB-wins-per-record semantics: rows the DB holds replace any
// in-memory entry under the same key, while in-memory entries the DB does
// not know are kept untouched. Idempotent per tenant; the id counter
// advances past any restored id so a post-restore create never collides.
// A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	runs, rights, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rm := e.runs[tenant]
	if rm == nil {
		rm = map[string]Run{}
		e.runs[tenant] = rm
	}
	for _, r := range runs {
		rm[r.ID] = r
		if n, cerr := strconv.Atoi(strings.TrimPrefix(r.ID, "avr-")); cerr == nil && n > e.seq {
			e.seq = n
		}
	}
	rgm := e.rights[tenant]
	if rgm == nil {
		rgm = map[string]map[string]Right{}
		e.rights[tenant] = rgm
	}
	for _, rt := range rights {
		perRun := rgm[rt.RunID]
		if perRun == nil {
			perRun = map[string]Right{}
			rgm[rt.RunID] = perRun
		}
		perRun[rt.MemberRef] = rt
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

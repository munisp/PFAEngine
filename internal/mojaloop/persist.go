package mojaloop

// persist.go — boot restore (NFR-10), mirroring the platform's engine
// conventions (internal/accrued): the engine keeps its fast in-memory
// maps and writes through to the Repo on every mutation — best-effort,
// persist.OnError style, never fatal to the hot path. Restore
// rehydrates a tenant with DB-wins-per-record semantics; a nil repo is
// a no-op (in-memory mode).

import "context"

// Restore rehydrates the tenant's transfers from the durable repo with
// DB-wins-per-record semantics: rows the DB holds replace any
// in-memory entry under the same (tenant, transfer_id) key, while
// in-memory entries the DB does not know are kept untouched.
// Idempotent per tenant. A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	rows, err := repo.ListByTenant(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.transfers[tenant]
	if m == nil {
		m = map[string]*Transfer{}
		e.transfers[tenant] = m
	}
	for _, row := range rows {
		row := row
		m[row.TransferID] = &row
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

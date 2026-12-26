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
//
// Wave 19 exception to DB-wins: for legacy rows written before
// migration 0038 (ilp_condition/ilp_fulfil NULL → ""), a condition or
// fulfil still held only in memory is KEPT (never wiped by the empty DB
// value) so hub-mode fulfil verification does not go fail-closed on a
// condition the process legitimately knows. Rows with a persisted
// condition always win outright.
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
		// Wave 19 legacy fallback: rows written before migration 0038
		// carry ilp_condition = NULL (restored as ""). If this process
		// still holds the condition in memory (the transfer was created
		// before the migration/deploy and never re-persisted), keep the
		// in-memory value so hub-mode fulfil verification does not turn
		// fail-closed against a condition it actually knows. DB-wins is
		// preserved for every row that HAS a persisted condition.
		if row.Condition == "" {
			if live, ok := m[row.TransferID]; ok && live.Condition != "" {
				row.Condition = live.Condition
			}
		}
		if row.Fulfil == "" {
			if live, ok := m[row.TransferID]; ok && live.Fulfil != "" {
				row.Fulfil = live.Fulfil
			}
		}
		m[row.TransferID] = &row
	}
	// Wave 20: rehydrate the bulk batches + transaction requests
	// (0039) with the same DB-wins-per-record semantics, so a replayed
	// bulk / txn-request after a restart is still a duplicate and a
	// PENDING request survives for the member decision.
	bulks, err := repo.BulkListByTenant(ctx, tenant)
	if err != nil {
		return err
	}
	bm := e.bulks[tenant]
	if bm == nil {
		bm = map[string]*BulkRecord{}
		e.bulks[tenant] = bm
	}
	for _, b := range bulks {
		b := b
		bm[b.BulkTransferID] = &b
	}
	txns, err := repo.TxnListByTenant(ctx, tenant)
	if err != nil {
		return err
	}
	tm := e.txnRequests[tenant]
	if tm == nil {
		tm = map[string]*TxnRequest{}
		e.txnRequests[tenant] = tm
	}
	for _, tr := range txns {
		tr := tr
		tm[tr.TxnRequestID] = &tr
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

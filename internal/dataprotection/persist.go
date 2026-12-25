package dataprotection

// persist.go — write-through durability + boot restore (NFR-10). The
// engine keeps its fast in-memory maps and writes through to the attached
// Repo on every mutation, best-effort in the platform's persist.OnError
// style: a repo failure is reported, never fatal to the hot path. Restore
// rehydrates one tenant from the durable store with DB-wins-per-entity
// semantics: rows the DB holds replace any in-memory entry under the same
// id, while in-memory entries the DB does not know are kept untouched.

import (
	"context"

	"github.com/munisp/pfaengine/internal/persist"
)

// writeThrough persists one entity best-effort. A nil repo is a no-op.
func (e *Engine) writeThrough(save func(Repo) error) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := save(repo); err != nil {
		persist.OnError(err)
	}
}

// Restore rehydrates the tenant's register from the durable repo at boot
// with DB-wins-per-entity semantics. Idempotent per tenant; the id
// counters are advanced past every restored id so post-restore
// registrations never collide. A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	res, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dpos[tenant] == nil {
		e.dpos[tenant] = map[string]DPO{}
	}
	for _, d := range res.DPOs {
		e.dpos[tenant][d.ID] = d
		e.bumpSeq(tenant, "dpo", d.ID)
	}
	if e.dpias[tenant] == nil {
		e.dpias[tenant] = map[string]DPIA{}
	}
	for _, d := range res.DPIAs {
		e.dpias[tenant][d.ID] = d
		e.bumpSeq(tenant, "dpia", d.ID)
	}
	if e.processors[tenant] == nil {
		e.processors[tenant] = map[string]ProcessorAgreement{}
	}
	for _, p := range res.Processors {
		e.processors[tenant][p.ID] = p
		e.bumpSeq(tenant, "proc", p.ID)
	}
	if e.returns[tenant] == nil {
		e.returns[tenant] = map[int]AuditReturn{}
	}
	for _, a := range res.AuditReturns {
		e.returns[tenant][a.Year] = a
	}
	if e.breaches[tenant] == nil {
		e.breaches[tenant] = map[string]Breach{}
	}
	for _, b := range res.Breaches {
		e.breaches[tenant][b.ID] = b
		e.bumpSeq(tenant, "br", b.ID)
	}
	if e.vapt[tenant] == nil {
		e.vapt[tenant] = map[string]VAPTEngagement{}
	}
	for _, v := range res.VAPT {
		e.vapt[tenant][v.ID] = v
		e.bumpSeq(tenant, "vapt", v.ID)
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

package migration

// persist.go — write-through durability + boot restore (NFR-10),
// mirroring the internal/dataprotection / internal/autopay pattern. The
// engine keeps its fast in-memory maps and writes through to the
// attached Repo on every mutation, best-effort in the platform's
// persist.OnError style: a repo failure is reported, never fatal to the
// hot path. Restore rehydrates one tenant from the durable store with
// DB-wins-per-entity semantics: rows the DB holds replace any in-memory
// entity under the same key, while in-memory entities the DB does not
// know are kept untouched.

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/persist"
)

// Repo is the durable write-through surface (implemented by
// store.MigrationRepo over migration_batch / migration_map / rsa_merge;
// tests use in-memory fakes). Every method is nil-safe by convention: a
// nil repo (in-memory mode) is a no-op that returns nil error / empty
// loads.
type Repo interface {
	SaveBatch(ctx context.Context, b Batch) error
	SaveRow(ctx context.Context, r MapRow) error
	SaveMerge(ctx context.Context, m Merge) error
	// LoadAll returns everything Restore needs for one tenant:
	// batches, their mapping rows, and merge decisions.
	LoadAll(ctx context.Context, tenant string) (batches []Batch, rows []MapRow, merges []Merge, err error)
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// keeps the engine purely in-memory.
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the platform wiring
// style (member registry / autopay).
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// repoSnapshot reads the repo under the engine lock.
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

// writeThrough persists one mutation best-effort. A nil repo is a
// no-op; errors are reported to persist.OnError and swallowed by
// design (never fatal to the hot path).
func (e *Engine) writeThrough(save func(Repo) error) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := save(repo); err != nil {
		persist.OnError(err)
	}
}

// Restore rehydrates the tenant's batches, mapping rows and merge
// decisions from the durable repo at boot with DB-wins-per-entity
// semantics. Idempotent per tenant; the id sequences are advanced past
// every restored id so post-restore creations never collide. A nil
// repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	batches, rows, merges, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.batches[tenant] == nil {
		e.batches[tenant] = map[string]*Batch{}
	}
	for _, b := range batches {
		b := b
		e.batches[tenant][b.ID] = &b
		bumpSeq(e.batchSeq, tenant, "mig-", b.ID)
	}
	if e.rows[tenant] == nil {
		e.rows[tenant] = map[string]map[string]*MapRow{}
	}
	for _, r := range rows {
		r := r
		if e.rows[tenant][r.BatchID] == nil {
			e.rows[tenant][r.BatchID] = map[string]*MapRow{}
		}
		e.rows[tenant][r.BatchID][r.SourceRef] = &r
	}
	if e.merges[tenant] == nil {
		e.merges[tenant] = map[string]*Merge{}
	}
	for _, m := range merges {
		m := m
		e.merges[tenant][m.ID] = &m
		bumpSeq(e.mergeSeq, tenant, "mrg-", m.ID)
		if m.Status == MergeExecuted && m.LedgerRef != "" && m.ExecutedAt != nil {
			e.instructions = append(e.instructions, LedgerInstruction{
				Ref: m.LedgerRef, TenantID: tenant, MergeID: m.ID,
				PrimaryRSA: m.PrimaryRSA, DuplicateRSA: m.DuplicateRSA,
				Memo:     "RSA merge " + m.ID + ": move balance from duplicate RSA " + m.DuplicateRSA + " to primary RSA " + m.PrimaryRSA + " (dual-controlled decision record)",
				IssuedAt: *m.ExecutedAt,
			})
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

// bumpSeq advances the per-tenant sequence for prefix past the numeric
// suffix of id ("mig-12" -> 12) so freshly generated ids never collide
// with restored ones (mirrors benefit.bumpSeq).
func bumpSeq(seq map[string]int, tenant, prefix, id string) {
	if !strings.HasPrefix(id, prefix) {
		return
	}
	if n, err := strconv.Atoi(id[len(prefix):]); err == nil && n > seq[tenant] {
		seq[tenant] = n
	}
}

func sortBatches(bs []Batch) {
	sort.Slice(bs, func(i, j int) bool { return bs[i].ID < bs[j].ID })
}

func sortRows(rs []MapRow) {
	sort.Slice(rs, func(i, j int) bool { return rs[i].SourceRef < rs[j].SourceRef })
}

func sortMerges(ms []Merge) {
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
}

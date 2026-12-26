package audit

// Wave 6 (durability): the WORM chain write-through contract.
//
// The Store stays the fast in-memory projection; a Repo makes Postgres the
// single authority for the chain (same write-through + replay pattern as
// internal/ledger/persist.go):
//
//   - Append: the tenant chain is fast-forwarded once (boot recovery —
//     the projection learns the durable tip), then the Repo assigns the
//     durable seq, prev_hash and hash atomically under tenant-scoped
//     serialization (pg_advisory_xact_lock — see internal/store/
//     audit_repo.go for the fork analysis) and the durable row is
//     projected. Events already in the DB are never duplicated into
//     memory: Restore merges by durable seq.
//   - Restore/RestoreAll: replay the durable chain(s) into the
//     projection on boot; idempotent and safe to call repeatedly.
//     VerifyAt then verifies the full durable chain, keeping the
//     scheduler audit-verify job semantics intact.
//   - VerifyDB: verifies the chains directly against the durable store
//     (defence in depth — the WORM triggers block UPDATE/DELETE, but
//     superuser maintenance via session_replication_role='replica' can
//     mutate rows; verification must still catch it).
//
// A write-through failure never breaks the hot path: it is reported via
// OnError (same convention as persist.OnError / ledger.OnError) and the
// event stays in the local chain; the next boot Restore reconciles.

import (
	"context"
	"fmt"
	"sort"
)

// bgCtx is the ambient context for write-through calls from the
// context-free Append/Export APIs (mirrors ledger.persistLocked).
var bgCtx = context.Background

// Repo is the durable write-through contract for the audit chain. The
// Postgres implementation is internal/store.AuditRepo; tests use fakes.
//
// Append must be atomic with chain-tip assignment: concurrent Appends to
// the same tenant chain (from any number of services) must serialize so
// prev_hash links can never fork, and the returned Event carries the
// durable seq/prev_hash/hash actually stored. LoadChain returns the whole
// tenant chain ordered by seq. LoadEventsAfter returns the tenant's durable
// events with seq > afterSeq (read-through refresh: several services share
// one tenant chain, so each Store re-syncs its projection around its own
// Append). Tenants lists every tenant with at least one durable event.
type Repo interface {
	Append(ctx context.Context, e Event) (Event, error)
	LoadChain(ctx context.Context, tenantID string) ([]Event, error)
	LoadEventsAfter(ctx context.Context, tenantID string, afterSeq uint64) ([]Event, error)
	Tenants(ctx context.Context) ([]string, error)
}

// OnError receives durable write-through / fast-forward failures. Append
// never fails the hot path on a Repo error, but failures must never be
// silent in production: main wires this to the structured logger; tests
// replace it to assert on failures.
var OnError = func(error) {}

// AttachRepo wires the durable write-through repository. Passing nil
// detaches it (in-memory fallback). The Store API is unchanged for all
// existing callers.
func (s *Store) AttachRepo(r Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repo = r
}

// AttachReadRepo wires an OPTIONAL read-only repo — typically a pool
// opened against READ_DATABASE_URL (a streaming read replica, see
// docs/PG-HA.md). Only read-only, replication-lag-tolerant paths use it:
// VerifyDB (nightly chain verification), Export (dual-control inspection
// read) and the reindex chain snapshot. Append, Restore and the
// read-through projection refresh keep using the primary repo — the
// projection backs the search fallback and must never read a lagging
// replica (read-your-own-write). Passing nil detaches it; read paths then
// fall back to the primary repo. LAG CAVEAT: callers accept that reads
// may trail the primary by the replication lag.
func (s *Store) AttachReadRepo(r Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readRepo = r
}

// readRepoOr returns the read repo when attached, else the primary repo.
// Callers hold s.mu.
func (s *Store) readRepoOr() Repo {
	if s.readRepo != nil {
		return s.readRepo
	}
	return s.repo
}

// Restore replays the durable chain of one tenant into the projection.
// Events already projected (by durable seq) are skipped, so Restore is
// idempotent and safe to call on boot and repeatedly. It returns the
// number of newly projected events. Without an attached Repo it is a
// no-op (0, nil).
func (s *Store) Restore(ctx context.Context, tenantID string) (int, error) {
	s.mu.Lock()
	repo := s.repo
	s.mu.Unlock()
	if repo == nil {
		return 0, nil
	}
	chain, err := repo.LoadChain(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mergeLocked(tenantID, chain), nil
}

// RestoreAll replays every durable tenant chain (boot recovery for the
// audit service). It returns the total number of newly projected events.
// Without an attached Repo it is a no-op (0, nil).
func (s *Store) RestoreAll(ctx context.Context) (int, error) {
	s.mu.Lock()
	repo := s.repo
	s.mu.Unlock()
	if repo == nil {
		return 0, nil
	}
	tenants, err := repo.Tenants(ctx)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, t := range tenants {
		chain, err := repo.LoadChain(ctx, t)
		if err != nil {
			return total, err
		}
		s.mu.Lock()
		total += s.mergeLocked(t, chain)
		s.mu.Unlock()
	}
	return total, nil
}

// refreshLocked re-syncs the tenant projection from the durable chain
// (read-through refresh): boot fast-forward on first touch (full chain
// load), then an incremental LoadEventsAfter(afterSeq) so events appended
// by OTHER services sharing this tenant chain are merged and the
// projection never forks against the durable store. Callers pass the base
// seq the refresh must cover — after a write-through this is the PRE-append
// seq, because a concurrently committing event can hold a lower seq than
// the one the repo just assigned to us. Failures are reported via OnError;
// the projection retries on the next Append/Restore. Callers hold s.mu.
func (s *Store) refreshLocked(ctx context.Context, tenantID string, afterSeq uint64) {
	if !s.restored[tenantID] {
		chain, err := s.repo.LoadChain(ctx, tenantID)
		if err != nil {
			OnError(fmt.Errorf("audit: fast-forward tenant %s: %w", tenantID, err))
			return
		}
		s.mergeLocked(tenantID, chain)
		return
	}
	events, err := s.repo.LoadEventsAfter(ctx, tenantID, afterSeq)
	if err != nil {
		OnError(fmt.Errorf("audit: refresh tenant %s: %w", tenantID, err))
		return
	}
	s.mergeLocked(tenantID, events)
}

// mergeLocked projects durable events not yet known (by seq) and marks the
// tenant restored. Returns the number of newly projected events.
// Callers hold s.mu.
func (s *Store) mergeLocked(tenantID string, chain []Event) int {
	applied := 0
	for _, e := range chain {
		if s.known[tenantID][e.Seq] {
			continue
		}
		s.appendLocked(e)
		applied++
	}
	s.restored[tenantID] = true
	return applied
}

// VerifyDB verifies every durable tenant chain directly against the
// attached Repo and reports the (tenant, seq) of the first corrupt row —
// the defence-in-depth check behind the WORM triggers: even a superuser
// mutation via session_replication_role='replica' (the sanctioned
// maintenance path, migration 0017) rewrites prev/hash linkage or payload
// bytes and is detected here. Without an attached Repo it falls back to
// the in-memory VerifyAt (tenant/seq of the first bad projected event).
// With a read replica attached (AttachReadRepo) verification reads the
// replica: LAG CAVEAT — a chain verified there may be a prefix of the
// primary's chain, which is fine for tamper detection (linkage is
// checked, not freshness) but the newest events may not be covered yet.
func (s *Store) VerifyDB(ctx context.Context) (string, uint64, error) {
	s.mu.Lock()
	repo := s.readRepoOr()
	s.mu.Unlock()
	if repo == nil {
		idx, err := s.VerifyAt()
		if err != nil {
			e := s.Events()[idx]
			return e.TenantID, e.Seq, err
		}
		return "", 0, nil
	}
	tenants, err := repo.Tenants(ctx)
	if err != nil {
		return "", 0, err
	}
	sort.Strings(tenants) // deterministic first-failure reporting
	for _, tenant := range tenants {
		chain, err := repo.LoadChain(ctx, tenant)
		if err != nil {
			return "", 0, err
		}
		prev := ""
		for i := range chain {
			e := &chain[i]
			if e.PrevHash != prev || e.Hash != computeHash(prev, e) {
				return tenant, e.Seq, fmt.Errorf("%w at seq %d (tenant %s)", ErrChainBroken, e.Seq, tenant)
			}
			prev = e.Hash
		}
	}
	return "", 0, nil
}

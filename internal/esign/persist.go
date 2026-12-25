package esign

// Wave 13 (Track A, NFR-10 durability): the write-through contract behind
// the esign engine, mirroring internal/audit/persist.go.
//
//   - AttachRepo wires the durable repository (internal/store.ESignRepo);
//     nil detaches it (pure in-memory dev/test mode).
//   - SaveSession write-throughs are best-effort: failures are reported to
//     persist.OnError and never break the hot path (same convention as the
//     audit store's degraded mode); the next boot Restore reconciles.
//   - Freeze is the exception: it must be atomic with chain-tip
//     assignment, so the Repo assigns seq/prev_hash under a tenant-scoped
//     advisory lock (see internal/store/esign_repo.go for the fork
//     analysis). A domain conflict (document already frozen) is returned
//     to the caller fail-closed; an infrastructure failure degrades to the
//     in-memory chain (reported, reconciled at boot).
//   - Restore rehydrates one tenant with DB-wins semantics: durable rows
//     replace the in-memory projection (boot recovery + lazy first-touch
//     fast-forward, so replica restarts never resurrect stale sessions).

import (
	"context"
	"fmt"

	"github.com/munisp/pfaengine/internal/persist"
)

// Repo is the durable write-through contract for esign. The Postgres
// implementation is internal/store.ESignRepo; tests use fakes.
//
// Freeze must be atomic with chain-tip assignment: concurrent executions
// in one tenant must serialize so prev_hash links can never fork, and the
// returned row carries the durable seq/prev_hash actually stored. A
// (tenant, document_id) conflict must return ErrDocumentFrozen.
type Repo interface {
	SaveSession(ctx context.Context, s Session) error
	LoadSessions(ctx context.Context, tenantID string) ([]Session, error)
	Freeze(ctx context.Context, f Freeze) (Freeze, error)
	LoadFreezes(ctx context.Context, tenantID string) ([]Freeze, error)
}

// AttachRepo wires the durable write-through repository. Passing nil
// detaches it (in-memory fallback). The Engine API is unchanged for all
// callers.
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
	e.restored = map[string]bool{} // force fast-forward against the new repo
}

// SetRepo is the AttachRepo alias used by the member-svc wiring (mirrors
// the member registry's SetRepo convention).
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// Restore replays the durable sessions + freeze rows of one tenant into
// the projection (DB-wins per tenant: the durable state REPLACES the
// tenant's in-memory maps). Idempotent and safe to call on boot and
// repeatedly; without an attached Repo it is a no-op (nil error).
func (e *Engine) Restore(ctx context.Context, tenantID string) error {
	e.mu.Lock()
	repo := e.repo
	e.mu.Unlock()
	if repo == nil {
		return nil
	}
	sessions, err := repo.LoadSessions(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("esign: restore sessions %s: %w", tenantID, err)
	}
	freezes, err := repo.LoadFreezes(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("esign: restore freezes %s: %w", tenantID, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.applyRestoreLocked(tenantID, sessions, freezes)
	return nil
}

// applyRestoreLocked swaps the tenant projection to the durable state.
// Callers hold e.mu.
func (e *Engine) applyRestoreLocked(tenantID string, sessions []Session, freezes []Freeze) {
	// DB-wins: drop the tenant's projected sessions and re-project durable
	// rows; other tenants are untouched.
	for id, s := range e.sessions {
		if s.TenantID == tenantID {
			delete(e.sessions, id)
		}
	}
	maxSeq := 0
	for _, s := range sessions {
		sc := s
		e.sessions[s.ID] = &sc
		if n := parseSessionSeq(s.ID); n > maxSeq {
			maxSeq = n
		}
	}
	if maxSeq > e.seq {
		e.seq = maxSeq
	}
	e.freezes[tenantID] = map[string]*Freeze{}
	e.tips[tenantID] = ""
	e.nextSeq[tenantID] = 0
	for _, f := range freezes {
		e.appendFreezeLocked(f)
	}
	e.restored[tenantID] = true
}

// ensureRestoredLocked fast-forwards the tenant projection from the
// durable store on first touch (boot recovery when the service restarted
// without the boot Restore loop). Failures are reported via
// persist.OnError and the engine continues on the in-memory projection
// (degraded mode — same convention as the audit store); the next touch
// retries. Callers hold e.mu.
func (e *Engine) ensureRestoredLocked(tenantID string) {
	repo := e.repo
	if repo == nil || e.restored[tenantID] {
		return
	}
	ctx := context.Background()
	sessions, err := repo.LoadSessions(ctx, tenantID)
	if err != nil {
		persist.OnError(fmt.Errorf("esign: fast-forward sessions %s: %w", tenantID, err))
		return
	}
	freezes, err := repo.LoadFreezes(ctx, tenantID)
	if err != nil {
		persist.OnError(fmt.Errorf("esign: fast-forward freezes %s: %w", tenantID, err))
		return
	}
	e.applyRestoreLocked(tenantID, sessions, freezes)
}

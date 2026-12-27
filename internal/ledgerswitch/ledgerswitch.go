// Package ledgerswitch implements the Wave 16 Track B ledger backend
// switch (AC-05 groundwork): TigerBeetle becomes the main-ledger hot
// path while the Postgres journal stays as shadow/backup.
//
// The switch is transparent to money-path call sites: they keep calling
// OpenAccount/Post on a Backend and never learn which engine is primary.
//
// Consistency model:
//   - Post is primary-first and fail-closed: if the primary (TigerBeetle)
//     rejects the posting, the error is returned and the shadow is never
//     touched — money can never silently bypass the main ledger.
//   - On primary success the entry is mirrored into the shadow journal
//     idempotently (dedupe by reference — the same convention every
//     member-svc call site already uses for idempotent re-uploads). A
//     shadow write failure never fails the money path: it is reported
//     via OnError (same convention as persist.OnError / ledger.OnError)
//     and counted in Status.ShadowLag. The primary is the truth; the
//     shadow is a backup/read-model that ops catches up.
//   - Reads (Balance / Entries / TrialBalance) are served from the
//     SHADOW. This keeps every existing read path — balance endpoints,
//     statements, trial-balance reports and, critically, the
//     ref-scan idempotency (ledgerReferences over Entries) — working
//     against the complete Postgres projection while TigerBeetle
//     proves parity (tbgate.LedgerParity). Serving reads from the
//     primary before parity is proven would break replay tooling that
//     diffes the Go journal, and ref-scans would miss entries that
//     failed to mirror.
package ledgerswitch

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// Backend is the exact subset of the ledger engine API used by
// cmd/member-svc, enumerated from the call sites (Wave 16 audit):
// OpenAccount (11 sites), Post (11), Balance (8), Entries (2 direct +
// every ledgerReferences ref-scan for idempotency), TrialBalance (1).
// Engine-specific bootstrap methods (AttachRepo, AttachAccountRecorder,
// SetBus, Restore, Reverse, Accounts) stay on the concrete engine and
// are deliberately NOT part of this interface.
type Backend interface {
	OpenAccount(a ledger.Account) error
	Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error)
	Balance(accountID string) money.Kobo
	Entries() []ledger.Entry
	TrialBalance() map[string]money.Kobo
	// Status reports the operating mode and switch health (see Status).
	Status() Status
}

// TBEngine is the write-path subset of Track A's internal/tbledger
// engine contract the switch drives as primary: OpenAccount + Post.
// Reads never touch the primary (they are served from the shadow — see
// the package doc), so the interface stays minimal; parity tooling
// consumes Track A's Journal feed directly. The interface is satisfied
// implicitly, keeping the switch free of any internal/tbledger /
// tigerbeetle-go import.
type TBEngine interface {
	OpenAccount(a ledger.Account) error
	Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error)
}

// *ledger.Ledger satisfies TBEngine, which keeps tests able to fake the
// primary with the reference engine.
var _ TBEngine = (*ledger.Ledger)(nil)

// CtxEngine is the ctx-native shape of Track A's *tbledger.Engine
// (OpenAccount/Post carry a context.Context). The money-path call sites
// behind Backend carry no request context — the pre-existing
// ledger.Engine contract is ctx-free — so the boot factory bridges with
// AdaptTB (context.Background on the write path; TB operations are
// cluster-timeout bounded client-side).
type CtxEngine interface {
	OpenAccount(ctx context.Context, a ledger.Account) error
	Post(ctx context.Context, tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error)
}

// ctxEngineAdapter adapts a CtxEngine to the ctx-free TBEngine.
type ctxEngineAdapter struct{ e CtxEngine }

func (a ctxEngineAdapter) OpenAccount(acct ledger.Account) error {
	return a.e.OpenAccount(context.Background(), acct)
}

func (a ctxEngineAdapter) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	return a.e.Post(context.Background(), tenantID, memo, reference, postings)
}

// AdaptTB bridges a ctx-native engine (Track A's *tbledger.Engine, which
// satisfies CtxEngine structurally) onto the switch's TBEngine. A nil
// engine stays nil so ResolveBackend keeps rejecting it fail-closed.
func AdaptTB(e CtxEngine) TBEngine {
	if e == nil {
		return nil
	}
	return ctxEngineAdapter{e}
}

// Status is the switch health snapshot (mode, primary_ok,
// shadow_lag_count). ShadowLag counts shadow write failures that were
// absorbed (the money path succeeded on the primary); a non-zero value
// means the backup journal is behind and ops must reconcile.
type Status struct {
	Mode      string `json:"mode"`
	PrimaryOK bool   `json:"primary_ok"`
	ShadowLag int64  `json:"shadow_lag_count"`
}

// OnError receives absorbed shadow-write failures (same convention as
// persist.OnError / ledger.OnError): the money path must never break on
// a backup-journal failure, but the failure must never be silent. main
// wires this to the structured logger; tests replace it to assert.
//
// Note: durable write-through failures inside the shadow engine's own
// Repo keep surfacing via ledger.OnError (the pre-existing Wave-2
// policy); OnError here covers engine-level shadow failures the switch
// observes directly.
var OnError = func(error) {}

// PostgresBackend wraps the existing engine with zero behavior change —
// the default backend (LEDGER_BACKEND=postgres) until the AC-05 gate
// passes.
type PostgresBackend struct {
	Engine *ledger.Ledger
}

var _ Backend = PostgresBackend{}

func (b PostgresBackend) OpenAccount(a ledger.Account) error { return b.Engine.OpenAccount(a) }

func (b PostgresBackend) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	return b.Engine.Post(tenantID, memo, reference, postings)
}

func (b PostgresBackend) Balance(accountID string) money.Kobo { return b.Engine.Balance(accountID) }

func (b PostgresBackend) Entries() []ledger.Entry { return b.Engine.Entries() }

func (b PostgresBackend) TrialBalance() map[string]money.Kobo { return b.Engine.TrialBalance() }

// Status always reports the Postgres engine as the (only) healthy
// primary; there is no shadow to lag.
func (b PostgresBackend) Status() Status {
	return Status{Mode: ModePostgres, PrimaryOK: true}
}

// DualBackend runs TigerBeetle (Primary) as the main-ledger hot path
// with the Postgres engine (Shadow) as backup journal and read model.
// Writes are primary-first and fail-closed; reads are served from the
// shadow (see package doc for the rationale).
type DualBackend struct {
	Primary TBEngine
	Shadow  *ledger.Ledger

	mode string

	mu        sync.Mutex
	primaryOK bool
	shadowLag int64
}

var _ Backend = (*DualBackend)(nil)

// NewDualBackend builds the dual backend; mode is recorded verbatim in
// Status (ModeTigerBeetle or its alias ModeDual — see resolve.go for the
// mode semantics decision).
func NewDualBackend(mode string, primary TBEngine, shadow *ledger.Ledger) *DualBackend {
	return &DualBackend{Primary: primary, Shadow: shadow, mode: mode, primaryOK: true}
}

// OpenAccount opens the account on the primary first, then mirrors it
// into the shadow. Re-opening an existing account is idempotent
// (ErrAccountExist) on either side, mirroring the engine contract call
// sites already rely on. A primary failure (other than ErrAccountExist)
// is returned WITHOUT touching the shadow.
func (b *DualBackend) OpenAccount(a ledger.Account) error {
	err := b.Primary.OpenAccount(a)
	if err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		b.setPrimaryOK(false)
		return err
	}
	b.setPrimaryOK(true)
	if err := b.Shadow.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		b.noteShadowLag(fmt.Errorf("ledgerswitch: shadow open account %q: %w", a.ID, err))
	}
	return nil
}

// Post writes the entry to the primary first. A primary error is
// returned WITHOUT touching the shadow — fail-closed: money never
// silently bypasses the main ledger. On primary success the entry is
// mirrored into the shadow journal idempotently (dedupe by reference:
// a retry after a shadow-side crash never double-posts the backup). A
// shadow failure is reported via OnError, counted in ShadowLag, and the
// primary's entry is returned with SUCCESS — the primary is the truth,
// the shadow is backup.
func (b *DualBackend) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	e, err := b.Primary.Post(tenantID, memo, reference, postings)
	if err != nil {
		b.setPrimaryOK(false)
		return ledger.Entry{}, err
	}
	b.setPrimaryOK(true)
	if err := b.shadowPost(tenantID, memo, reference, postings); err != nil {
		b.noteShadowLag(fmt.Errorf("ledgerswitch: shadow post ref %q: %w", reference, err))
	}
	return e, nil
}

// shadowPost mirrors one entry into the shadow journal, skipping refs
// the shadow already holds (idempotent retry). The shadow mints its own
// "le-N" IDs; the caller keeps the primary's entry.
//
// Wave 31 perf: the dedupe uses the engine's O(1) reference index
// (ledger.Ledger.HasReference) instead of copying and rescanning the
// whole journal per post — the old path made dual-write Post O(journal)
// and copied the full entry slice every call (~0.34 ms/op at 1k
// entries, growing linearly). Semantics are unchanged: the index is
// maintained on every journal append, including cross-engine Restore
// merges, so a ref restored from the durable journal still dedupes.
func (b *DualBackend) shadowPost(tenantID, memo, reference string, postings []ledger.Posting) error {
	if reference != "" && b.Shadow.HasReference(reference) {
		return nil // already mirrored — idempotent dedupe
	}
	_, err := b.Shadow.Post(tenantID, memo, reference, postings)
	return err
}

// Balance is served from the SHADOW — the complete Postgres projection
// every existing read path and ref-scan idempotency relies on.
func (b *DualBackend) Balance(accountID string) money.Kobo {
	return b.Shadow.Balance(accountID)
}

// Entries returns the shadow journal (regulator replay + ref-scan
// idempotency source).
func (b *DualBackend) Entries() []ledger.Entry { return b.Shadow.Entries() }

// TrialBalance is served from the shadow (see Balance).
func (b *DualBackend) TrialBalance() map[string]money.Kobo {
	return b.Shadow.TrialBalance()
}

// Status snapshots the switch health.
func (b *DualBackend) Status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Status{Mode: b.mode, PrimaryOK: b.primaryOK, ShadowLag: b.shadowLag}
}

func (b *DualBackend) setPrimaryOK(ok bool) {
	b.mu.Lock()
	b.primaryOK = ok
	b.mu.Unlock()
}

func (b *DualBackend) noteShadowLag(err error) {
	b.mu.Lock()
	b.shadowLag++
	b.mu.Unlock()
	OnError(err)
}

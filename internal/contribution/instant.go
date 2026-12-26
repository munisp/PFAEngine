package contribution

// instant.go — G9: instant PPP/VC top-up records (additive).
//
// An InstantTopup is a member-initiated instant collection on a payment
// rail (Paystack, OPay, NIP). The top-up is INITIATED here and settles on
// one of two confirmation paths: the signed instant-rail webhook
// (HMAC-verified settlement event; see InstantStore.Settle) or the
// existing recon/settlement fallback when the custodian statement line
// arrives — the rail reference is the recon anchor in both. No money
// moves in this record: it is the idempotency and audit anchor for the
// rail instruction.

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// InstantStatus is the top-up lifecycle (settlement lands via recon or
// via the signed instant-rail webhook).
type InstantStatus string

const (
	// InstantPending — instruction issued; awaiting the member's payment
	// and the custodian settlement line (recon confirms).
	InstantPending InstantStatus = "PENDING"
	// InstantConfirmed — settlement confirmed (signed rail webhook or the
	// recon fallback). Terminal: the member-RSA credit has been posted.
	InstantConfirmed InstantStatus = "CONFIRMED"
	// InstantFailed — the rail reported the collection failed/expired.
	// Terminal: no credit is posted.
	InstantFailed InstantStatus = "FAILED"
)

// ConfirmResult is the outcome of applying a rail confirmation event to a
// stored top-up.
type ConfirmResult string

const (
	// ConfirmApplied — PENDING → CONFIRMED/FAILED transition applied; the
	// caller posts the member-RSA credit for CONFIRMED.
	ConfirmApplied ConfirmResult = "APPLIED"
	// ConfirmDuplicate — the event was already applied (same event id, or
	// the top-up already sits in the same terminal state). Idempotent
	// replay: the caller must NOT post again.
	ConfirmDuplicate ConfirmResult = "DUPLICATE"
	// ConfirmUnknown — no top-up under the event's reference.
	ConfirmUnknown ConfirmResult = "UNKNOWN_REFERENCE"
	// ConfirmConflict — the event contradicts the stored top-up (amount
	// mismatch, or the top-up is already in the OPPOSITE terminal state).
	// Fail-closed: never applied.
	ConfirmConflict ConfirmResult = "CONFLICT"
)

// InstantTopup is one instant collection intent.
type InstantTopup struct {
	Reference string        `json:"reference"` // idempotency + recon anchor
	TenantID  string        `json:"tenant_id"`
	MemberID  string        `json:"member_id"`
	Rail      string        `json:"rail"` // paystack | opay | nip
	Amount    money.Kobo    `json:"amount_kobo"`
	Status    InstantStatus `json:"status"`
	// EFCCReportable flags single lodgments ≥ ₦5,000,000 (Jun-2024 VC
	// circular: large voluntary contributions are reportable to the EFCC).
	EFCCReportable bool      `json:"efcc_reportable"`
	InitiatedAt    time.Time `json:"initiated_at"`
	// SettledAt marks the terminal transition (webhook confirmation or
	// failure); nil while PENDING. FailureReason carries the rail's reason
	// on FAILED.
	SettledAt     *time.Time `json:"settled_at,omitempty"`
	FailureReason string     `json:"failure_reason,omitempty"`
	// DeviceID is the OPTIONAL opaque client-generated device identifier
	// captured at initiation (Wave 26, migration 0042): the member-facing
	// rails are where device context honestly exists (unlike employer
	// remittance files — docs/ML-A5-H9.md §6). '' when the client omits
	// it (fail-open capture; never required, never PII-derived).
	DeviceID string `json:"device_id,omitempty"`
}

// InstantRecord is one durable instant_topup row (Wave 11 Track A,
// NFR-10): the InstantTopup plus the persistence anchors the volatile
// struct never carried — the idempotency key (the byKey index entry)
// and the last applied settlement event id (the webhook replay anchor).
// SessionID is reserved for the NIP rail's session id (” = none).
type InstantRecord struct {
	Topup          InstantTopup
	IdempotencyKey string // '' = no key (random reference, no replay triple)
	SessionID      string // NIP session id; '' on the other rails
	EventID        string // last applied settlement event; '' while PENDING
}

// InstantRepo is the durable store contract for instant top-ups
// (db/migrations/0022_instant_topup.sql; the Postgres implementation is
// internal/store.InstantRepo). All methods are ctx-first; a nil concrete
// repo is a safe no-op (platform nil-safe repo convention).
type InstantRepo interface {
	// Save upserts one record keyed (tenant, reference): first insert
	// keeps created_at, later saves advance the settle state.
	Save(ctx context.Context, rec InstantRecord) error
	// GetByReference returns the record under a rail reference (the
	// webhook/recon anchor); found=false when absent.
	GetByReference(ctx context.Context, tenantID, reference string) (InstantRecord, bool, error)
	// GetByIdempotencyKey returns the record for the idempotency triple
	// (member + amount + key), matching InstantStore.Get semantics;
	// found=false when absent.
	GetByIdempotencyKey(ctx context.Context, memberID string, amount money.Kobo, key string) (InstantRecord, bool, error)
	// LoadAll lists a tenant's records for boot restore, oldest first.
	LoadAll(ctx context.Context, tenantID string) ([]InstantRecord, error)
}

// InstantStore is the in-memory idempotency ledger for instant top-ups.
// The durable anchor is the deterministic rail reference (the recon flow
// re-derives it); the store prevents duplicate rail calls inside one
// process. It additionally indexes by rail reference (the webhook/recon
// anchor) and tracks applied webhook event ids for replay safety.
//
// Wave 11 Track A (NFR-10): with an InstantRepo attached the store
// writes through on Put/Settle (best-effort, persist.OnError style —
// never fatal to the hot path) and Restore rehydrates the tenant's rows
// at boot so a rail webhook for a pre-restart top-up settles instead of
// failing closed 404 UNKNOWN_REFERENCE.
type InstantStore struct {
	mu       sync.Mutex
	byKey    map[string]InstantTopup
	byRef    map[string]InstantTopup
	seenEvts map[string]bool
	repo     InstantRepo
}

func NewInstantStore() *InstantStore {
	return &InstantStore{
		byKey:    map[string]InstantTopup{},
		byRef:    map[string]InstantTopup{},
		seenEvts: map[string]bool{},
	}
}

// idemKey scopes an idempotency key to member + amount so a reused key
// with a different amount can never replay a stale instruction.
func idemKey(memberID string, amount money.Kobo, key string) string {
	return memberID + "|" + strconv.FormatInt(int64(amount), 10) + "|" + key
}

// Get returns the stored top-up for the idempotency triple.
func (s *InstantStore) Get(memberID string, amount money.Kobo, key string) (InstantTopup, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.byKey[idemKey(memberID, amount, key)]
	return t, ok
}

// Put records a new top-up under its idempotency triple. Callers check
// Get first; a duplicate Put is a no-op (first write wins — a replay must
// never shift the reference). A genuinely new reference writes through to
// the durable repo (best-effort — a repo failure never fails the Put).
func (s *InstantStore) Put(t InstantTopup, key string) {
	s.mu.Lock()
	k := idemKey(t.MemberID, t.Amount, key)
	if _, exists := s.byKey[k]; !exists {
		s.byKey[k] = t
	}
	added := false
	if t.Reference != "" {
		if _, exists := s.byRef[t.Reference]; !exists {
			s.byRef[t.Reference] = t
			added = true
		}
	}
	s.mu.Unlock()
	// Write-through outside the lock: a repo hiccup must never stall the
	// hot path; the failure is reported via persist.OnError.
	if added {
		s.writeThrough(InstantRecord{Topup: t, IdempotencyKey: key})
	}
}

// ByReference returns the stored top-up for a rail reference (the
// webhook/recon anchor).
func (s *InstantStore) ByReference(reference string) (InstantTopup, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.byRef[reference]
	return t, ok
}

// Settle applies a signed rail settlement event (webhook confirmation or
// failure) to the stored top-up, transitioning PENDING → CONFIRMED or
// PENDING → FAILED. The event id is the replay anchor: the same event id
// applied twice returns ConfirmDuplicate and never re-posts. Fail-closed:
// an unknown reference, an amount mismatch, or an opposite terminal state
// is ConfirmConflict/ConfirmUnknown and changes nothing.
//
// The caller owns the ledger credit: only ConfirmApplied on a CONFIRMED
// target means "post the member-RSA credit now".
func (s *InstantStore) Settle(eventID, reference string, amount money.Kobo, target InstantStatus, reason string, at time.Time) (InstantTopup, ConfirmResult) {
	s.mu.Lock()
	if s.seenEvts[eventID] {
		t, _ := s.byRef[reference]
		s.mu.Unlock()
		return t, ConfirmDuplicate
	}
	t, ok := s.byRef[reference]
	if !ok {
		s.mu.Unlock()
		return InstantTopup{}, ConfirmUnknown
	}
	if t.Amount != amount {
		s.mu.Unlock()
		return t, ConfirmConflict
	}
	switch t.Status {
	case InstantConfirmed, InstantFailed:
		// Terminal: same outcome is an idempotent replay, the opposite
		// outcome is a contradiction — never silently flip.
		if t.Status == target {
			s.seenEvts[eventID] = true
			s.mu.Unlock()
			return t, ConfirmDuplicate
		}
		s.mu.Unlock()
		return t, ConfirmConflict
	}
	t.Status = target
	t.SettledAt = &at
	if target == InstantFailed {
		t.FailureReason = reason
	}
	s.byRef[reference] = t
	// Keep every idempotency-key entry for this reference in step so a
	// replayed initiation returns the settled state.
	for k, v := range s.byKey {
		if v.Reference == reference {
			s.byKey[k] = t
		}
	}
	s.seenEvts[eventID] = true
	s.mu.Unlock()
	// The terminal transition is durable too: the event id persists as the
	// replay anchor so a post-restart re-delivery stays a duplicate no-op.
	s.writeThrough(InstantRecord{Topup: t, EventID: eventID})
	return t, ConfirmApplied
}

// AttachRepo wires the durable write-through repo (Wave 11 Track A).
// Nil-safe: a nil repo disables persistence (in-memory mode, e.g.
// DATABASE_URL unset).
func (s *InstantStore) AttachRepo(r InstantRepo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the member registry's
// SetRepo wiring in cmd/member-svc.
func (s *InstantStore) SetRepo(r InstantRepo) { s.AttachRepo(r) }

// repoSnapshot returns the attached repo (nil when in-memory only).
func (s *InstantStore) repoSnapshot() InstantRepo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repo
}

// writeThrough persists one record best-effort in the platform's
// persist.OnError style: a repo failure is reported, never fatal to the
// hot path. A nil repo is a no-op.
func (s *InstantStore) writeThrough(rec InstantRecord) {
	repo := s.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.Save(context.Background(), rec); err != nil {
		persist.OnError(err)
	}
}

// Restore rehydrates the tenant's instant top-ups from the durable repo
// at boot with DB-wins-per-reference semantics: rows the DB holds
// replace any in-memory entry under the same reference (including every
// idempotency-key entry pointing at it), while in-memory entries the DB
// does not know are kept untouched (they were never persisted — e.g.
// repo writes that failed mid-flight are not silently dropped). Applied
// event ids restore into the replay anchor set, so a webhook event
// re-delivered after a restart is still a duplicate no-op. A nil repo is
// a no-op.
func (s *InstantStore) Restore(ctx context.Context, tenantID string) error {
	repo := s.repoSnapshot()
	if repo == nil {
		return nil
	}
	rows, err := repo.LoadAll(ctx, tenantID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range rows {
		t := rec.Topup
		if t.Reference == "" {
			continue
		}
		s.byRef[t.Reference] = t
		if rec.IdempotencyKey != "" {
			s.byKey[idemKey(t.MemberID, t.Amount, rec.IdempotencyKey)] = t
		}
		// Keep every idempotency-key entry for this reference in step
		// with the durable (settled) state.
		for k, v := range s.byKey {
			if v.Reference == t.Reference {
				s.byKey[k] = t
			}
		}
		if rec.EventID != "" {
			s.seenEvts[rec.EventID] = true
		}
	}
	return nil
}

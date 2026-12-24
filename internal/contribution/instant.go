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
	"strconv"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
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
}

// InstantStore is the in-memory idempotency ledger for instant top-ups.
// The durable anchor is the deterministic rail reference (the recon flow
// re-derives it); the store prevents duplicate rail calls inside one
// process. It additionally indexes by rail reference (the webhook/recon
// anchor) and tracks applied webhook event ids for replay safety.
type InstantStore struct {
	mu       sync.Mutex
	byKey    map[string]InstantTopup
	byRef    map[string]InstantTopup
	seenEvts map[string]bool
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
// never shift the reference).
func (s *InstantStore) Put(t InstantTopup, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey(t.MemberID, t.Amount, key)
	if _, exists := s.byKey[k]; !exists {
		s.byKey[k] = t
	}
	if t.Reference != "" {
		if _, exists := s.byRef[t.Reference]; !exists {
			s.byRef[t.Reference] = t
		}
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
	defer s.mu.Unlock()
	if s.seenEvts[eventID] {
		t, _ := s.byRef[reference]
		return t, ConfirmDuplicate
	}
	t, ok := s.byRef[reference]
	if !ok {
		return InstantTopup{}, ConfirmUnknown
	}
	if t.Amount != amount {
		return t, ConfirmConflict
	}
	switch t.Status {
	case InstantConfirmed, InstantFailed:
		// Terminal: same outcome is an idempotent replay, the opposite
		// outcome is a contradiction — never silently flip.
		if t.Status == target {
			s.seenEvts[eventID] = true
			return t, ConfirmDuplicate
		}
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
	return t, ConfirmApplied
}

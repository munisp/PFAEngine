package contribution

// instant.go — G9: instant PPP/VC top-up records (additive).
//
// An InstantTopup is a member-initiated instant collection on a payment
// rail (Paystack, OPay, NIP). The top-up is INITIATED here and settles on
// the existing recon/settlement flow when the custodian statement line
// arrives (webhook-free by design for now — the rail reference is the
// recon anchor; a signed-callback confirmation path is a documented
// follow-up). No money moves in this record: it is the idempotency and
// audit anchor for the rail instruction.

import (
	"strconv"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// InstantStatus is the top-up lifecycle (settlement lands via recon).
type InstantStatus string

const (
	// InstantPending — instruction issued; awaiting the member's payment
	// and the custodian settlement line (recon confirms).
	InstantPending InstantStatus = "PENDING"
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
}

// InstantStore is the in-memory idempotency ledger for instant top-ups.
// The durable anchor is the deterministic rail reference (the recon flow
// re-derives it); the store prevents duplicate rail calls inside one
// process.
type InstantStore struct {
	mu    sync.Mutex
	byKey map[string]InstantTopup
}

func NewInstantStore() *InstantStore {
	return &InstantStore{byKey: map[string]InstantTopup{}}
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
}

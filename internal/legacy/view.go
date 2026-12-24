package legacy

// view.go — member-facing READ MODEL (G10 consolidated retirement view).
//
// This is an additive, read-side projection only: the compliance engine
// (Scheme, Compliant, FeeModel) is unchanged. The ViewStore holds the
// per-member legacy entitlements (AES/CPFA/ABS) and pre-2004 NSITF
// credits that the consolidated one-view endpoint reads back. Ingestion
// of entitlements from scheme-migration tooling is a separate follow-up;
// the store is deliberately dumb (additive writes, no lifecycle).

import (
	"sync"

	"github.com/munisp/pfaengine/internal/money"
)

// Entitlement is one legacy-scheme entitlement line on the member's
// consolidated retirement view. All amounts are integer kobo (NGN) —
// legacy schemes are naira-denominated by definition.
type Entitlement struct {
	MemberID string     `json:"member_id"`
	Scheme   SchemeKind `json:"scheme"`
	Amount   money.Kobo `json:"entitlement_kobo"`
	Note     string     `json:"note"` // e.g. "AES balance confirmed by custodian 2024-12"
}

// ViewStore is the thread-safe read model: per-member entitlement lines
// plus the summed NSITF credit.
type ViewStore struct {
	mu       sync.RWMutex
	byMember map[string][]Entitlement
	nsitf    map[string]money.Kobo
}

func NewViewStore() *ViewStore {
	return &ViewStore{byMember: map[string][]Entitlement{}, nsitf: map[string]money.Kobo{}}
}

// Put records (appends) a legacy entitlement for a member. Additive by
// design — the migration tooling owns correction semantics.
func (s *ViewStore) Put(e Entitlement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byMember[e.MemberID] = append(s.byMember[e.MemberID], e)
}

// CreditNSITF adds a recognized pre-2004 NSITF credit (BR-28) to the
// member's read-model total.
func (s *ViewStore) CreditNSITF(c NSITFCredit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nsitf[c.MemberID] += c.Amount
}

// Entitlements returns the member's legacy entitlement lines (copy).
func (s *ViewStore) Entitlements(memberID string) []Entitlement {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Entitlement, len(s.byMember[memberID]))
	copy(out, s.byMember[memberID])
	return out
}

// NSITFTotal returns the member's total recognized NSITF credit (kobo).
func (s *ViewStore) NSITFTotal(memberID string) money.Kobo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nsitf[memberID]
}

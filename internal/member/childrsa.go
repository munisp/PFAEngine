package member

// Wave 13 (Track B): child RSAs — parents/guardians register under-18
// RSAs for their children. Rules enforced here:
//
//   - The guardian must be an ACTIVE adult (18+) member; adulthood is
//     provable only from a recorded DOB — a missing/unparseable guardian
//     DOB fails CLOSED (ErrGuardianNotAdult).
//   - The child must be under 18 at opening, provable from the DOB; a
//     missing/unparseable child DOB fails CLOSED (ErrChildNotMinor).
//   - The guardian's NDPA consent must be recorded and referenced
//     (consent_ref; the Wave-4 consent_record step is NEVER backfilled,
//     so the reference ties the RSA to an explicit consent artefact).
//   - Withdrawals from a child RSA are blocked until the holder turns
//     18. The enforced gate is Registry.WithdrawalBlocked: the
//     member-svc PPP contingent-withdrawal route consults it, and the
//     benefit-claim intake (internal/benefit Submit — ageYears is
//     caller-supplied there) must consult it for RSA-level claims; the
//     registry is the single source of the minor-blocking decision.

import (
	"fmt"
	"time"
)

// ChildRSAInput carries the registration payload for OpenChildRSA.
type ChildRSAInput struct {
	GuardianID   string // guardian/parent person ID (must be ACTIVE adult)
	ChildName    string
	DOB          string // child date of birth, YYYY-MM-DD
	FundID       string
	Relationship string // guardian-to-child relationship (parent, guardian, ...)
	ConsentRef   string // recorded NDPA consent reference (never backfilled)
}

// AgeYears computes whole years between a YYYY-MM-DD date of birth and
// asOf. An empty or unparseable DOB is an error — callers decide whether
// to fail closed.
func AgeYears(dob string, asOf time.Time) (int, error) {
	if dob == "" {
		return 0, fmt.Errorf("member: date of birth required")
	}
	t, err := time.Parse("2006-01-02", dob)
	if err != nil {
		return 0, fmt.Errorf("member: invalid date of birth %q", dob)
	}
	age := asOf.Year() - t.Year()
	if asOf.Month() < t.Month() || (asOf.Month() == t.Month() && asOf.Day() < t.Day()) {
		age--
	}
	return age, nil
}

// OpenChildRSA registers an under-18 RSA for a child of an existing
// guardian member: it creates the child's person record and a Child-
// flagged RSA carrying the guardian linkage and consent reference. All
// validations fail closed on missing DOBs; both rows write through to
// the repo before returning.
func (r *Registry) OpenChildRSA(tenantID string, in ChildRSAInput) (*Person, *RSA, error) {
	now := time.Now().UTC()
	if in.Relationship == "" {
		return nil, nil, ErrRelationshipRequired
	}
	if in.ConsentRef == "" {
		return nil, nil, ErrConsentRequired
	}
	childAge, err := AgeYears(in.DOB, now)
	if err != nil || childAge >= 18 {
		// Missing/unparseable DOB fails closed; 18+ opens a regular RSA.
		return nil, nil, ErrChildNotMinor
	}

	r.mu.Lock()
	guardian, ok := r.persons[in.GuardianID]
	if !ok {
		r.mu.Unlock()
		return nil, nil, ErrNotFound
	}
	if guardian.Category != CatActive {
		r.mu.Unlock()
		return nil, nil, ErrGuardianNotActive
	}
	guardianCopy := *guardian
	r.mu.Unlock()
	gAge, err := AgeYears(guardianCopy.DOB, now)
	if err != nil || gAge < 18 {
		// Fail closed: adulthood must be provable from a recorded DOB.
		return nil, nil, ErrGuardianNotAdult
	}

	r.mu.Lock()
	r.seq++
	child := &Person{
		ID: fmt.Sprintf("prs-%d", r.seq), TenantID: tenantID, FullName: in.ChildName,
		DOB: in.DOB, Category: CatActive, CreatedAt: now,
	}
	r.persons[child.ID] = child
	r.seq++
	rsa := &RSA{
		ID: fmt.Sprintf("rsa-%d", r.seq), TenantID: tenantID, PersonID: child.ID,
		FundID: in.FundID, Status: "ACTIVE", PINStatus: PINRequested, OpenedAt: now,
		Child: true, GuardianPersonID: in.GuardianID,
		GuardianRelationship: in.Relationship, GuardianConsentRef: in.ConsentRef,
	}
	r.rsas[rsa.ID] = rsa
	childCopy, rsaCopy := *child, *rsa
	r.mu.Unlock()
	// Write-through (no-op in-memory mode): the child person and the
	// guardian-linked RSA are durable before the caller proceeds.
	r.savePerson(childCopy)
	r.saveRSA(rsaCopy)
	return child, rsa, nil
}

// ChildrenByGuardian lists the child RSAs registered under a guardian.
func (r *Registry) ChildrenByGuardian(guardianID string) []*RSA {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*RSA
	for _, rsa := range r.rsas {
		if rsa.Child && rsa.GuardianPersonID == guardianID {
			out = append(out, rsa)
		}
	}
	return out
}

// WithdrawalBlocked reports whether withdrawals are blocked for a
// person's RSA at asOf: a child RSA stays blocked until the holder
// turns 18, and a child RSA whose holder DOB is missing/unparseable
// fails CLOSED (blocked). Non-child RSAs are never blocked here.
func (r *Registry) WithdrawalBlocked(personID string, asOf time.Time) (bool, error) {
	r.mu.Lock()
	p, ok := r.persons[personID]
	var rsa *RSA
	if ok {
		for _, candidate := range r.rsas {
			if candidate.PersonID == personID {
				rsa = candidate
				break
			}
		}
	}
	if !ok || rsa == nil {
		r.mu.Unlock()
		return false, ErrNotFound
	}
	blocked := false
	if rsa.Child {
		age, err := AgeYears(p.DOB, asOf)
		blocked = err != nil || age < 18 // fail closed on missing DOB
	}
	r.mu.Unlock()
	return blocked, nil
}

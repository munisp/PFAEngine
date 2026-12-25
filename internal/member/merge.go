package member

// merge.go — Wave 14 (Track A): engine-level RSA merge. Wave 13 built
// the M&A migration suite's dual-controlled merge DECISION records
// (internal/migration) at the mapping level; the actual member-engine
// merge was the documented follow-up this file closes.
//
// Semantics (PenCom multiple-PIN resolution): an RSA merge retires a
// DUPLICATE RSA of the SAME contributor into the PRIMARY RSA. It is not
// a general account-transfer primitive:
//   - both RSAs must exist (resolved by PenCom PIN, with an RSA-ID
//     fallback), belong to the tenant, and be ACTIVE;
//   - both must belong to the same person (person_id match) —
//     cross-person merges are rejected (ErrCrossPersonMerge);
//   - the duplicate's nominees and employment history move to the
//     primary (registry IDs preserved; write-through re-homes the
//     durable rows — the nominee/rsa_employment upserts re-key rsa_id);
//   - nominee shares are fail-closed: primary+duplicate shares must
//     stay within 100% (ErrNomineeSharesOverflow) — staff fix the
//     allocations before re-executing;
//   - the duplicate flips to the terminal Status MERGED with PINStatus
//     MERGED. Its PIN stays recorded (audit trail) and stays RESERVED
//     in the byPIN index (PenCom PINs are never recycled), but lookups
//     skip it: RSAByPIN and RSAByPerson never return a MERGED RSA, so
//     self-service (OwnsRSA claim resolution, balance/one-view reads)
//     only ever sees the surviving primary. Restore re-indexes merged
//     PINs as reserved-but-unresolvable exactly like the live merge.
//
// Idempotent replay: merging an already-MERGED duplicate is a no-op
// success. A migration-suite execution that crashed between the ledger
// posting and the decision stamp retries cleanly (the ledger reference
// is idempotent; this merge then replays).
//
// Ordering: the ledger balance move is posted BEFORE this engine merge
// runs (money safe first — see internal/migration ExecuteMerge); this
// method only mutates registry state and never touches money.
//
// Durability: every mutation writes through to the attached Repo
// (moved nominee/employment rows re-home by idempotent upsert; the
// duplicate RSA re-saves with its terminal statuses) and Restore
// rebuilds the exact post-merge state. Publishes rsa.merged after the
// lock releases; Restore never republishes.

import (
	"errors"
	"fmt"

	"github.com/munisp/pfaengine/internal/events"
)

const (
	// StatusMerged is the terminal RSA account status for a duplicate RSA
	// retired by MergeRSA. MERGED RSAs keep their rows (audit trail) but
	// are excluded from RSAByPIN / RSAByPerson lookups.
	StatusMerged = "MERGED"
	// PINMerged is the terminal PIN lifecycle status of a merged
	// duplicate: the PIN remains recorded and reserved but no longer
	// resolves to a usable RSA.
	PINMerged PINStatus = "MERGED"
)

var (
	// ErrRSANotActive rejects a merge whose primary or duplicate RSA is
	// not ACTIVE (SUSPENDED/CLOSED RSAs need staff remediation first).
	ErrRSANotActive = errors.New("member: RSA is not ACTIVE")
	// ErrCrossPersonMerge rejects merging RSAs of different persons —
	// per PenCom, an RSA merge resolves duplicate PINs of ONE contributor.
	ErrCrossPersonMerge = errors.New("member: RSA merge requires both RSAs to belong to the same person (duplicate-PIN resolution)")
	// ErrNomineeSharesOverflow rejects a merge whose combined nominee
	// shares would exceed 100% (fail-closed; staff adjust allocations).
	ErrNomineeSharesOverflow = errors.New("member: merged nominee shares exceed 100%")
)

// resolveMergeRSALocked finds an RSA by PenCom PIN (byPIN index) with an
// RSA-ID fallback. MERGED duplicates drop out of the live lookups but
// keep their PIN recorded, so a retried execution still resolves them
// here and MergeRSA can recognize the idempotent replay. Callers hold
// r.mu.
func (r *Registry) resolveMergeRSALocked(ref string) (*RSA, bool) {
	if id, ok := r.byPIN[ref]; ok {
		if rsa := r.rsas[id]; rsa != nil {
			return rsa, true
		}
	}
	if rsa, ok := r.rsas[ref]; ok { // RSA-ID form
		return rsa, true
	}
	// Merged duplicates are not in byPIN after a restart (Restore indexes
	// ISSUED/merged PINs reserved, see persist.go) — find them by their
	// retained PIN so replay after rehydration is recognized.
	for _, rsa := range r.rsas {
		if rsa.PIN == ref && rsa.Status == StatusMerged {
			return rsa, true
		}
	}
	return nil, false
}

// MergeRSA retires the duplicate RSA into the primary (same contributor,
// PenCom multiple-PIN resolution). See the file header for the full
// semantics. Safe for concurrent use; the mutation is durable
// (write-through) before the rsa.merged event fires.
func (r *Registry) MergeRSA(tenant, primaryRef, duplicateRef string) error {
	if r == nil {
		return ErrNotFound
	}
	r.mu.Lock()
	primary, ok := r.resolveMergeRSALocked(primaryRef)
	if !ok || primary.TenantID != tenant {
		r.mu.Unlock()
		return fmt.Errorf("%w: primary RSA %q", ErrNotFound, primaryRef)
	}
	dup, ok := r.resolveMergeRSALocked(duplicateRef)
	if !ok || dup.TenantID != tenant {
		r.mu.Unlock()
		return fmt.Errorf("%w: duplicate RSA %q", ErrNotFound, duplicateRef)
	}
	if primary.ID == dup.ID {
		r.mu.Unlock()
		return errors.New("member: primary and duplicate resolve to the same RSA")
	}
	// Idempotent replay: the duplicate is already terminally merged.
	if dup.Status == StatusMerged {
		r.mu.Unlock()
		return nil
	}
	if primary.Status != "ACTIVE" {
		r.mu.Unlock()
		return fmt.Errorf("%w: primary %s is %s", ErrRSANotActive, primary.ID, primary.Status)
	}
	if dup.Status != "ACTIVE" {
		r.mu.Unlock()
		return fmt.Errorf("%w: duplicate %s is %s", ErrRSANotActive, dup.ID, dup.Status)
	}
	if primary.PersonID != dup.PersonID {
		r.mu.Unlock()
		return ErrCrossPersonMerge
	}
	shares := 0
	for _, n := range primary.Nominees {
		shares += n.SharePercent
	}
	for _, n := range dup.Nominees {
		shares += n.SharePercent
	}
	if shares > 100 {
		r.mu.Unlock()
		return ErrNomineeSharesOverflow
	}
	// Move the associations: nominees and employment history re-home to
	// the primary keeping their registry-assigned IDs.
	movedNominees := append([]Nominee(nil), dup.Nominees...)
	movedEmployments := append([]Employment(nil), dup.Employment...)
	primary.Nominees = append(primary.Nominees, dup.Nominees...)
	primary.Employment = append(primary.Employment, dup.Employment...)
	dup.Nominees = nil
	dup.Employment = nil
	// Terminal duplicate: MERGED account + PIN status. The PIN stays in
	// byPIN (reserved — never recycled) but lookups skip MERGED RSAs.
	dup.Status = StatusMerged
	dup.PINStatus = PINMerged
	tenantID, primaryID, dupID, personID := dup.TenantID, primary.ID, dup.ID, dup.PersonID
	dupCopy := *dup
	r.mu.Unlock()
	// Write-through (no-op in-memory mode): re-home the moved rows (the
	// nominee/rsa_employment upserts re-key rsa_id) and persist the
	// duplicate's terminal state before the event fires.
	for _, n := range movedNominees {
		r.saveNominee(tenantID, primaryID, n)
	}
	for _, e := range movedEmployments {
		r.saveEmployment(tenantID, primaryID, e)
	}
	r.saveRSA(dupCopy)
	r.publish(events.New(events.TopicRSAMerged, tenantID, dupID, "member-svc", map[string]any{
		"duplicate_rsa_id": dupID, "primary_rsa_id": primaryID, "person_id": personID,
		"status": StatusMerged, "pin_status": string(PINMerged),
		"nominees_moved": len(movedNominees), "employments_moved": len(movedEmployments),
	}))
	return nil
}

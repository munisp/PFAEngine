// Package member implements FR-201/FR-107/SCM-03: the RSA registry,
// PenCom PIN issuance tracking, nominees with evidence, employment
// history, and member lifecycle categories.
package member

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

var (
	ErrNotFound      = errors.New("member: not found")
	ErrDuplicatePIN  = errors.New("member: RSA PIN already registered")
	ErrKYCIncomplete = errors.New("member: KYC incomplete; RSA cannot open")
	// ErrPINAlreadyIssued rejects re-issuing a different PIN (or failing) an
	// RSA whose PIN PenCom already issued.
	ErrPINAlreadyIssued = errors.New("member: RSA PIN already issued")
	// ErrPINNotRequested rejects failure acknowledgement for an RSA with no
	// outstanding PenCom PIN request.
	ErrPINNotRequested = errors.New("member: no outstanding PIN request")
	// ErrReasonRequired rejects a FAILED acknowledgement without a reason.
	ErrReasonRequired = errors.New("member: PIN failure reason required")

	// Wave 13 (Track B): child RSA registrations (under-18 RSAs opened by
	// a parent/guardian).
	// ErrGuardianNotActive rejects a child RSA whose guardian person is
	// not an ACTIVE member.
	ErrGuardianNotActive = errors.New("member: child RSA guardian must be an ACTIVE member")
	// ErrGuardianNotAdult rejects a child RSA whose guardian is under 18 —
	// or whose DOB is missing/unparseable (fail-closed: adulthood must be
	// provable).
	ErrGuardianNotAdult = errors.New("member: child RSA guardian must be an adult (18+) with a recorded DOB")
	// ErrChildNotMinor rejects a child RSA whose DOB is missing,
	// unparseable (fail-closed), or already 18+ at opening — an adult
	// must open a regular RSA.
	ErrChildNotMinor = errors.New("member: child RSA requires the holder to be under 18 with a recorded DOB")
	// ErrConsentRequired rejects a child RSA without the guardian's
	// recorded NDPA consent reference (consent_record is never
	// backfilled — Wave 4).
	ErrConsentRequired = errors.New("member: child RSA requires recorded guardian consent (consent_ref)")
	// ErrRelationshipRequired rejects a child RSA without the
	// guardian-to-child relationship.
	ErrRelationshipRequired = errors.New("member: child RSA requires the guardian relationship")
	// ErrMinorWithdrawal blocks withdrawals from a child RSA while the
	// holder is under 18 (fail-closed when the DOB is missing).
	ErrMinorWithdrawal = errors.New("member: child RSA withdrawals are blocked until the holder turns 18")
)

// Lifecycle categories drive rights and workflows (SCM-03).
type Category string

const (
	CatProspective Category = "PROSPECTIVE" // auto-enrolment pool
	CatActive      Category = "ACTIVE"
	CatDeferred    Category = "DEFERRED"
	CatPensioner   Category = "PENSIONER"
	CatBeneficiary Category = "BENEFICIARY"
)

type Person struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	FullName  string    `json:"full_name"`
	DOB       string    `json:"dob"`
	Phone     string    `json:"phone"`
	Email     string    `json:"email"`
	Category  Category  `json:"category"`
	CreatedAt time.Time `json:"created_at"`
}

type Nominee struct {
	// ID is assigned by AddNominee from the registry sequence; empty only
	// for nominees created before persistence was attached.
	ID           string `json:"id,omitempty"`
	Name         string `json:"name"`
	Relationship string `json:"relationship"`
	SharePercent int    `json:"share_percent"`
	EvidenceRef  string `json:"evidence_ref"` // FR-201: nominees with evidence
}

type Employment struct {
	// ID is assigned by AddEmployment from the registry sequence; empty only
	// for employment records created before persistence was attached.
	ID         string `json:"id,omitempty"`
	EmployerID string `json:"employer_id"`
	From       string `json:"from"`
	To         string `json:"to,omitempty"` // empty = current (open-ended) employment
}

type PINStatus string

const (
	PINRequested PINStatus = "REQUESTED"
	PINIssued    PINStatus = "ISSUED"
	PINFailed    PINStatus = "FAILED"
)

// RSA is a Retirement Savings Account (FR-201).
type RSA struct {
	ID             string       `json:"id"`
	TenantID       string       `json:"tenant_id"`
	PersonID       string       `json:"person_id"`
	PIN            string       `json:"pin"` // PenCom RSA PIN
	PINStatus      PINStatus    `json:"pin_status"`
	PINFailReason  string       `json:"pin_fail_reason,omitempty"` // PenCom rejection reason
	FundID         string       `json:"fund_id"`
	SchemeID       string       `json:"scheme_id"`
	Status         string       `json:"status"` // ACTIVE, SUSPENDED, CLOSED
	Nominees       []Nominee    `json:"nominees"`
	Employment     []Employment `json:"employment_history"`
	ContribRatePct int          `json:"contrib_rate_pct"` // voluntary top-up election
	OpenedAt       time.Time    `json:"opened_at"`

	// Wave 13 (Track B): child RSA linkage. Child flags an under-18 RSA
	// opened by a parent/guardian; withdrawals are blocked until the
	// holder turns 18 (Registry.WithdrawalBlocked). GuardianConsentRef
	// ties the RSA to the guardian's recorded NDPA consent
	// (consent_record; never backfilled).
	Child                bool   `json:"child,omitempty"`
	GuardianPersonID     string `json:"guardian_person_id,omitempty"`
	GuardianRelationship string `json:"guardian_relationship,omitempty"`
	GuardianConsentRef   string `json:"guardian_consent_ref,omitempty"`
}

type Registry struct {
	mu      sync.Mutex
	persons map[string]*Person
	rsas    map[string]*RSA
	byPIN   map[string]string
	seq     int
	bus     events.Publisher // nil = no-op (SetBus)
	repo    Repo             // nil = in-memory only (SetRepo)
}

func NewRegistry() *Registry {
	return &Registry{persons: map[string]*Person{}, rsas: map[string]*RSA{}, byPIN: map[string]string{}}
}

// SetBus attaches the event backbone (nil-safe: publishing becomes a
// no-op). AckPIN emits rsa.pin.issued and FailPIN emits rsa.pin.failed;
// envelopes carry IDs and statuses only — never the PIN itself.
func (r *Registry) SetBus(b events.Publisher) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bus = b
}

// publish emits an envelope outside the registry lock; a nil registry or
// bus is a no-op.
func (r *Registry) publish(env events.Envelope) {
	if r == nil {
		return
	}
	r.mu.Lock()
	bus := r.bus
	r.mu.Unlock()
	if bus != nil {
		bus.Publish(env)
	}
}

func (r *Registry) CreatePerson(tenantID, name, dob, phone, email string) *Person {
	r.mu.Lock()
	r.seq++
	p := &Person{
		ID: fmt.Sprintf("prs-%d", r.seq), TenantID: tenantID, FullName: name,
		DOB: dob, Phone: phone, Email: email, Category: CatProspective, CreatedAt: time.Now().UTC(),
	}
	r.persons[p.ID] = p
	r.mu.Unlock()
	r.savePerson(*p) // write-through (no-op in-memory mode)
	return p
}

func (r *Registry) Person(id string) (*Person, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.persons[id]
	return p, ok
}

// OpenRSA requests PenCom PIN issuance and opens the account (FR-107).
// The PIN exchange runs through the regulator adapter; here we record the
// request and transition on acknowledgement.
func (r *Registry) OpenRSA(tenantID, personID, fundID, schemeID string, kycPassed bool) (*RSA, error) {
	r.mu.Lock()
	if _, ok := r.persons[personID]; !ok {
		r.mu.Unlock()
		return nil, ErrNotFound
	}
	if !kycPassed {
		r.mu.Unlock()
		return nil, ErrKYCIncomplete
	}
	r.seq++
	rsa := &RSA{
		ID: fmt.Sprintf("rsa-%d", r.seq), TenantID: tenantID, PersonID: personID,
		FundID: fundID, SchemeID: schemeID, Status: "ACTIVE",
		PINStatus: PINRequested, OpenedAt: time.Now().UTC(),
	}
	r.rsas[rsa.ID] = rsa
	var personCopy Person
	if p := r.persons[personID]; p != nil {
		p.Category = CatActive // SCM-03: PROSPECTIVE -> ACTIVE on RSA open
		personCopy = *p
	}
	rsaCopy := *rsa
	r.mu.Unlock()
	// Write-through (no-op in-memory mode): the new RSA and the person's
	// category transition are durable before the caller proceeds.
	r.saveRSA(rsaCopy)
	if personCopy.ID != "" {
		r.savePerson(personCopy)
	}
	return rsa, nil
}

// AckPIN records PenCom PIN issuance (INT-01): REQUESTED (or FAILED, after
// PenCom re-processing) -> ISSUED. Idempotent: repeating the ack with the
// same PIN on an already-ISSUED RSA is a no-op; a different PIN is rejected
// (ErrPINAlreadyIssued) and a PIN registered to another RSA is rejected
// (ErrDuplicatePIN). Publishes rsa.pin.issued after the lock releases.
func (r *Registry) AckPIN(rsaID, pin string) error {
	if r == nil {
		return ErrNotFound
	}
	r.mu.Lock()
	rsa, ok := r.rsas[rsaID]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	if rsa.PINStatus == PINIssued {
		if rsa.PIN == pin {
			r.mu.Unlock()
			return nil // idempotent replay
		}
		r.mu.Unlock()
		return fmt.Errorf("%w (rsa %s)", ErrPINAlreadyIssued, rsaID)
	}
	if owner, taken := r.byPIN[pin]; taken && owner != rsaID {
		r.mu.Unlock()
		return ErrDuplicatePIN
	}
	rsa.PIN = pin
	rsa.PINStatus = PINIssued
	rsa.PINFailReason = ""
	r.byPIN[pin] = rsaID
	tenant := rsa.TenantID
	rsaCopy := *rsa
	r.mu.Unlock()
	r.saveRSA(rsaCopy) // write-through before the event fires
	r.publish(events.New(events.TopicRSAPINIssued, tenant, rsaID, "pencom", map[string]any{
		"rsa_id": rsaID, "person_id": rsa.PersonID, "pin_status": string(PINIssued),
	}))
	return nil
}

// FailPIN records a failed PenCom PIN issuance (INT-01): REQUESTED ->
// FAILED with a mandatory reason. Idempotent on replay with the same
// reason; re-failing with a new reason updates the record. An ISSUED PIN
// can never fail (ErrPINAlreadyIssued). Publishes rsa.pin.failed after the
// lock releases.
func (r *Registry) FailPIN(rsaID, reason string) error {
	if r == nil {
		return ErrNotFound
	}
	if reason == "" {
		return ErrReasonRequired
	}
	r.mu.Lock()
	rsa, ok := r.rsas[rsaID]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	switch rsa.PINStatus {
	case PINIssued:
		r.mu.Unlock()
		return fmt.Errorf("%w (rsa %s)", ErrPINAlreadyIssued, rsaID)
	case PINFailed:
		if rsa.PINFailReason == reason {
			r.mu.Unlock()
			return nil // idempotent replay
		}
		rsa.PINFailReason = reason
		tenant := rsa.TenantID
		rsaCopy := *rsa
		r.mu.Unlock()
		r.saveRSA(rsaCopy) // write-through before the event fires
		r.publish(events.New(events.TopicRSAPINFailed, tenant, rsaID, "pencom", map[string]any{
			"rsa_id": rsaID, "person_id": rsa.PersonID,
			"pin_status": string(PINFailed), "reason": reason,
		}))
		return nil
	}
	rsa.PINStatus = PINFailed
	rsa.PINFailReason = reason
	tenant := rsa.TenantID
	rsaCopy := *rsa
	r.mu.Unlock()
	r.saveRSA(rsaCopy) // write-through before the event fires
	r.publish(events.New(events.TopicRSAPINFailed, tenant, rsaID, "pencom", map[string]any{
		"rsa_id": rsaID, "person_id": rsa.PersonID,
		"pin_status": string(PINFailed), "reason": reason,
	}))
	return nil
}

// RSAByPIN resolves a live RSA by its PenCom PIN. MERGED duplicates
// (Wave 14) keep their PIN reserved in the index but never resolve —
// self-service and staff PIN lookups only see surviving RSAs.
func (r *Registry) RSAByPIN(pin string) (*RSA, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.byPIN[pin]
	if !ok {
		return nil, false
	}
	rsa := r.rsas[id]
	if rsa == nil || rsa.Status == StatusMerged {
		return nil, false
	}
	return rsa, true
}

func (r *Registry) GetRSA(id string) (*RSA, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rsa, ok := r.rsas[id]
	return rsa, ok
}

// RSAByPerson returns the (first) live RSA registered to a person, so
// HTTP routes keyed on member/person IDs can resolve the account.
// MERGED duplicates (Wave 14) are skipped — only surviving RSAs resolve.
func (r *Registry) RSAByPerson(personID string) (*RSA, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rsa := range r.rsas {
		if rsa.PersonID == personID && rsa.Status != StatusMerged {
			return rsa, true
		}
	}
	return nil, false
}

func (r *Registry) AddNominee(rsaID string, n Nominee) error {
	r.mu.Lock()
	rsa, ok := r.rsas[rsaID]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	total := n.SharePercent
	for _, ex := range rsa.Nominees {
		total += ex.SharePercent
	}
	if total > 100 {
		r.mu.Unlock()
		return errors.New("member: nominee shares exceed 100%")
	}
	if n.ID == "" {
		r.seq++
		n.ID = fmt.Sprintf("nom-%d", r.seq)
	}
	rsa.Nominees = append(rsa.Nominees, n)
	tenant := rsa.TenantID
	r.mu.Unlock()
	r.saveNominee(tenant, rsaID, n) // write-through (no-op in-memory mode)
	return nil
}

// AddEmployment appends one employment record to the RSA's history
// (employer-change / transfer flows). The record carries a
// registry-assigned ID (empty only for records created before persistence
// was attached), and the mutation writes through to the repo — an empty
// To end-dates nothing: it records the member's current employment.
func (r *Registry) AddEmployment(rsaID string, e Employment) error {
	r.mu.Lock()
	rsa, ok := r.rsas[rsaID]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	if e.ID == "" {
		r.seq++
		e.ID = fmt.Sprintf("emp-%d", r.seq)
	}
	rsa.Employment = append(rsa.Employment, e)
	tenant := rsa.TenantID
	personID := rsa.PersonID
	r.mu.Unlock()
	r.saveEmployment(tenant, rsaID, e) // write-through (no-op in-memory mode)
	// Wave 30: employment.changed feeds the KYC/KYB trigger framework
	// (employment verification refresh). Boot restore merges history rows
	// directly into the registry, so only live transitions publish.
	r.publish(events.New(events.TopicEmploymentChanged, tenant, rsaID, "member", map[string]any{
		"rsa_id": rsaID, "person_id": personID, "employer_id": e.EmployerID,
		"employment_id": e.ID,
	}))
	return nil
}

// SetCategory drives lifecycle transitions (SCM-03). The transition is
// durable: it writes through to the repo when one is attached.
func (r *Registry) SetCategory(personID string, c Category) error {
	r.mu.Lock()
	p, ok := r.persons[personID]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	p.Category = c
	personCopy := *p
	r.mu.Unlock()
	r.savePerson(personCopy) // write-through (no-op in-memory mode)
	return nil
}

// ListPersons returns the tenant's registered persons (any lifecycle
// category) — used by the scheduled statement-generation job to iterate
// the member registry.
func (r *Registry) ListPersons(tenantID string) []*Person {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*Person
	for _, p := range r.persons {
		if p.TenantID == tenantID {
			out = append(out, p)
		}
	}
	return out
}

func (r *Registry) List(tenantID string) []*RSA {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*RSA
	for _, rsa := range r.rsas {
		if rsa.TenantID == tenantID {
			out = append(out, rsa)
		}
	}
	return out
}

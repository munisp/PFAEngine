// Package death implements FR-512 / BR-20: death-benefit claims. The RSA
// balance of a deceased member is paid to beneficiaries under a valid Will
// admitted to probate or a Letter of Administration (PRA 2014 s.8).
// Claims require death-certificate/burial-warrant documentation and NOK
// KYC, and payout is maker-checker enforced with an audit trail via the
// durable workflow (internal/workflow DeathClaimWorkflow).
package death

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
)

// DocType is the legal basis for the claim.
type DocType int

const (
	// WillProbate — valid Will admitted to probate.
	WillProbate DocType = iota
	// LetterOfAdmin — Letter of Administration (intestate).
	LetterOfAdmin
)

// ClaimStatus tracks the maker-checker lifecycle.
type ClaimStatus string

const (
	StatusSubmitted    ClaimStatus = "SUBMITTED"
	StatusDocsVerified ClaimStatus = "DOCS_VERIFIED"
	StatusApproved     ClaimStatus = "APPROVED" // ready for payout
)

var (
	ErrDocsNotVerified = errors.New("death: documents and NOK KYC must be verified before approval")
	ErrMakerChecker    = errors.New("death: approver must differ from submitter (maker-checker)")
	ErrAlreadyVerified = errors.New("death: documents already verified")
	ErrBadDocType      = errors.New("death: unknown document type")
	ErrNotFound        = errors.New("death: claim not found")
	ErrAlreadyApproved = errors.New("death: claim already approved")
)

// Claim is a death-benefit claim against a deceased member's RSA.
type Claim struct {
	ID           string      `json:"id,omitempty"`
	TenantID     string      `json:"tenant_id,omitempty"`
	RSA          string      `json:"rsa"`
	DeceasedName string      `json:"deceased_name"`
	DocType      DocType     `json:"doc_type"`
	NOKID        string      `json:"nok_id,omitempty"`      // next-of-kin / beneficiary link
	AmountKobo   money.Kobo  `json:"amount_kobo,omitempty"` // 0 = full RSA balance at payout
	DocsVerified bool        `json:"docs_verified"`
	NOKKYCPassed bool        `json:"nok_kyc_passed"`
	Status       ClaimStatus `json:"status"`
	SubmittedBy  string      `json:"submitted_by"`
	ApprovedBy   string      `json:"approved_by,omitempty"`
	SubmittedAt  time.Time   `json:"submitted_at"`
	// Payout linkage: the benefit claim and ledger entry through which the
	// deceased member's RSA was debited (INT-05 payout clearing).
	BenefitClaimID string `json:"benefit_claim_id,omitempty"`
	LedgerEntryID  string `json:"ledger_entry_id,omitempty"`
}

// NewClaim opens a claim in SUBMITTED status.
func NewClaim(rsa, deceasedName string, dt DocType, submittedBy string, at time.Time) (*Claim, error) {
	if dt != WillProbate && dt != LetterOfAdmin {
		return nil, ErrBadDocType
	}
	return &Claim{
		RSA: rsa, DeceasedName: deceasedName, DocType: dt,
		Status: StatusSubmitted, SubmittedBy: submittedBy, SubmittedAt: at,
	}, nil
}

// RequiredDocs lists the documents a claim of type dt must carry
// (BR-20): death certificate, burial warrant and NOK details, plus the
// Will admitted to probate or the Letter of Administration.
func RequiredDocs(dt DocType) []string {
	base := []string{"death_certificate", "burial_warrant", "nok_details"}
	switch dt {
	case WillProbate:
		return append(base, "will_admitted_to_probate")
	case LetterOfAdmin:
		return append(base, "letter_of_administration")
	}
	return base
}

// VerifyDocs marks the claim's documentation (and NOK KYC) verified.
// nokKYCPassed records the NOK identity-check outcome.
func (c *Claim) VerifyDocs(by string, nokKYCPassed bool) error {
	if c.DocsVerified {
		return ErrAlreadyVerified
	}
	c.DocsVerified = true
	c.NOKKYCPassed = nokKYCPassed
	if nokKYCPassed {
		c.Status = StatusDocsVerified
	}
	return nil
}

// Approve applies maker-checker: the approver must differ from the
// submitter, and documents plus NOK KYC must be verified first.
func (c *Claim) Approve(approver string) error {
	if approver == "" || approver == c.SubmittedBy {
		return fmt.Errorf("%w: %q", ErrMakerChecker, approver)
	}
	if !c.DocsVerified || !c.NOKKYCPassed {
		return ErrDocsNotVerified
	}
	c.ApprovedBy = approver
	c.Status = StatusApproved
	return nil
}

// ---------------------------------------------------------------------------
// Engine: tenant-scoped claim registry behind the HTTP surface (cmd/benefit)
// ---------------------------------------------------------------------------

// Engine manages death-benefit claims for one deployment. It is
// thread-safe, nil-receiver safe on read paths, and publishes
// claim.submitted / claim.decided on the Wave-3 backbone (after the lock
// releases) so death payouts ride the same topics as other benefit claims.
type Engine struct {
	mu     sync.Mutex
	claims map[string]*Claim
	seq    int
	bus    events.Publisher // nil = no-op (SetBus)
}

func NewEngine() *Engine { return &Engine{claims: map[string]*Claim{}} }

// SetBus attaches the event backbone (nil-safe no-op).
func (e *Engine) SetBus(b events.Publisher) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bus = b
}

// publish emits an envelope outside the engine lock; a nil engine or bus is
// a no-op.
func (e *Engine) publish(env events.Envelope) {
	if e == nil {
		return
	}
	e.mu.Lock()
	bus := e.bus
	e.mu.Unlock()
	if bus != nil {
		bus.Publish(env)
	}
}

func claimEvent(topic string, c *Claim, actor string) events.Envelope {
	return events.New(topic, c.TenantID, c.ID, actor, map[string]any{
		"claim_id": c.ID, "rsa_id": c.RSA, "type": "DEATH",
		"amount_kobo": int64(c.AmountKobo), "state": string(c.Status),
		"nok_id": c.NOKID,
	})
}

// Submit opens a death-benefit claim in SUBMITTED status (BR-20). The
// submitter identity is the staff member lodging the claim; amountKobo may
// be zero to pay out the full RSA balance at approval time.
func (e *Engine) Submit(tenantID, rsa, deceasedName string, dt DocType, nokID string, amountKobo money.Kobo, submittedBy string) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	c, err := NewClaim(rsa, deceasedName, dt, submittedBy, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.seq++
	c.ID = fmt.Sprintf("dcl-%06d", e.seq)
	c.TenantID = tenantID
	c.NOKID = nokID
	c.AmountKobo = amountKobo
	e.claims[c.ID] = c
	out := *c
	e.mu.Unlock()
	e.publish(claimEvent(events.TopicClaimSubmitted, &out, submittedBy))
	return &out, nil
}

// Get returns a copy of the claim, tenant-scoped.
func (e *Engine) Get(tenantID, id string) (*Claim, bool) {
	if e == nil {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		return nil, false
	}
	cp := *c
	return &cp, true
}

// List returns the tenant's claims, optionally filtered by status ("" =
// wildcard).
func (e *Engine) List(tenantID string, status ClaimStatus) []*Claim {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []*Claim{}
	for _, c := range e.claims {
		if c.TenantID != tenantID {
			continue
		}
		if status != "" && c.Status != status {
			continue
		}
		cp := *c
		out = append(out, &cp)
	}
	return out
}

// VerifyDocs records the document verification (death certificate, burial
// warrant, Will/LoA) and the NOK KYC outcome (BR-20).
func (e *Engine) VerifyDocs(tenantID, id, by string, nokKYCPassed bool) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		return nil, ErrNotFound
	}
	if err := c.VerifyDocs(by, nokKYCPassed); err != nil {
		return nil, err
	}
	cp := *c
	return &cp, nil
}

// RecordPayout binds the benefit payout (claim ID + ledger debit entry) to
// an approved claim. Idempotent on replay with the same IDs; a conflicting
// second payout is rejected so the RSA can never be debited twice for one
// claim.
func (e *Engine) RecordPayout(tenantID, id, benefitClaimID, ledgerEntryID string) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		return nil, ErrNotFound
	}
	if c.BenefitClaimID != "" {
		if c.BenefitClaimID == benefitClaimID && c.LedgerEntryID == ledgerEntryID {
			cp := *c
			return &cp, nil // idempotent replay
		}
		return nil, fmt.Errorf("death: claim %s already has payout %s", id, c.BenefitClaimID)
	}
	c.BenefitClaimID = benefitClaimID
	c.LedgerEntryID = ledgerEntryID
	cp := *c
	return &cp, nil
}

// Approve applies maker-checker and moves the claim to APPROVED (ready for
// payout). Publishes claim.decided after the lock releases.
func (e *Engine) Approve(tenantID, id, approver string) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		e.mu.Unlock()
		return nil, ErrNotFound
	}
	if c.Status == StatusApproved {
		e.mu.Unlock()
		return nil, ErrAlreadyApproved
	}
	if err := c.Approve(approver); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	cp := *c
	e.mu.Unlock()
	e.publish(claimEvent(events.TopicClaimDecided, &cp, approver))
	return &cp, nil
}

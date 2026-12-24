// Package death implements FR-512 / BR-20: death-benefit claims. The RSA
// balance of a deceased member is paid to beneficiaries under a valid Will
// admitted to probate or a Letter of Administration (PRA 2014 s.8).
// Claims require death-certificate/burial-warrant documentation and NOK
// KYC, and payout is maker-checker enforced with an audit trail via the
// durable workflow (internal/workflow DeathClaimWorkflow).
//
// Wave 8 (G4): death-benefit applications are EXCLUDED from the PenCom
// delegated-approvals circular (1 Jun 2025) — PRA 2014 s.8(2) still
// requires an explicit PenCom approval before payout. The lifecycle
// therefore gains a PenCom stage after the internal maker-checker
// approval:
//
//	SUBMITTED -> DOCS_VERIFIED -> APPROVED (internal, maker-checker)
//	  -> PENCOM_SUBMITTED (application lodged via the PenCas channel,
//	     internal/pencomrails PenCasClient)
//	  -> PENCOM_APPROVED (decision recorded, dual-control:
//	     recorder != internal approver) -> payout allowed
//	  -> PENCOM_REJECTED (terminal; NOK notified)
//
// Backward compatibility: claims that reached APPROVED before this change
// are pre-delegation legacy (PenComRequired == false) and remain payable
// on the old path; only claims submitted after this change carry
// PenComRequired == true and must clear the PenCom stage first.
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
	StatusApproved     ClaimStatus = "APPROVED" // internal maker-checker approval
	// Wave 8 (G4): PenCom approval stage (PRA 2014 s.8(2)).
	StatusPenComSubmitted ClaimStatus = "PENCOM_SUBMITTED" // application lodged via PenCas
	StatusPenComApproved  ClaimStatus = "PENCOM_APPROVED"  // decision recorded — payable
	StatusPenComRejected  ClaimStatus = "PENCOM_REJECTED"  // terminal
)

var (
	ErrDocsNotVerified = errors.New("death: documents and NOK KYC must be verified before approval")
	ErrMakerChecker    = errors.New("death: approver must differ from submitter (maker-checker)")
	ErrAlreadyVerified = errors.New("death: documents already verified")
	ErrBadDocType      = errors.New("death: unknown document type")
	ErrNotFound        = errors.New("death: claim not found")
	ErrAlreadyApproved = errors.New("death: claim already approved")
	// Wave 8 (G4) PenCom-stage errors.
	ErrPenComApprovalRequired = errors.New("death: PenCom approval (PRA 2014 s.8(2)) required before payout")
	ErrPenComBadState         = errors.New("death: claim is not in a state that accepts this PenCom transition")
	ErrPenComDualControl      = errors.New("death: PenCom decision recorder must differ from the internal approver (dual control)")
	ErrPenComRefRequired      = errors.New("death: PenCom decision reference is required")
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
	// PenCom approval stage (Wave 8 / G4, PRA 2014 s.8(2)). PenComRequired
	// is set at submission for every claim created after the delegation
	// circular took effect — death-benefit applications are NOT delegated.
	// Claims approved before this change have the zero value (false) and
	// are pre-delegation legacy: they remain payable without the stage.
	PenComRequired   bool      `json:"pencom_required"`
	PenComReceiptID  string    `json:"pencom_receipt_id,omitempty"` // PenCas submission receipt
	PenComRef        string    `json:"pencom_ref,omitempty"`        // PenCom decision reference
	PenComDecidedAt  time.Time `json:"pencom_decided_at,omitempty"` // decision date recorded by staff
	PenComRecordedBy string    `json:"pencom_recorded_by,omitempty"`
	// DepletedRSA flags en-bloc payouts that would exhaust the RSA — the
	// same s.8(2) PenCom-approval requirement (flagged on the PenCas
	// application so PenCom sees the depletion up front).
	DepletedRSA bool `json:"depleted_rsa,omitempty"`
	// Payout linkage: the benefit claim and ledger entry through which the
	// deceased member's RSA was debited (INT-05 payout clearing).
	BenefitClaimID string `json:"benefit_claim_id,omitempty"`
	LedgerEntryID  string `json:"ledger_entry_id,omitempty"`
}

// NewClaim opens a claim in SUBMITTED status. Every claim created after
// the delegation circular requires PenCom approval (PRA 2014 s.8(2));
// pre-delegation legacy claims are rehydrated with PenComRequired left
// false and stay payable on the old path.
func NewClaim(rsa, deceasedName string, dt DocType, submittedBy string, at time.Time) (*Claim, error) {
	if dt != WillProbate && dt != LetterOfAdmin {
		return nil, ErrBadDocType
	}
	return &Claim{
		RSA: rsa, DeceasedName: deceasedName, DocType: dt,
		Status: StatusSubmitted, SubmittedBy: submittedBy, SubmittedAt: at,
		PenComRequired: true,
	}, nil
}

// Payable reports whether the payout may proceed: legacy claims
// (PenComRequired == false) are payable once internally approved; claims
// under the post-delegation regime must have a recorded PenCom approval.
func (c *Claim) Payable() bool {
	if !c.PenComRequired {
		return c.Status == StatusApproved
	}
	return c.Status == StatusPenComApproved
}

// SubmitPenCom records that the s.8(2) approval application was lodged
// with PenCom (via the PenCas channel) and moves the claim to
// PENCOM_SUBMITTED. receiptID is the rail's acknowledgement reference.
func (c *Claim) SubmitPenCom(receiptID string) error {
	if c.Status == StatusPenComSubmitted && c.PenComReceiptID == receiptID && receiptID != "" {
		return nil // idempotent replay of the same submission
	}
	if c.Status != StatusApproved || !c.PenComRequired {
		return fmt.Errorf("%w (status=%s pencom_required=%v)", ErrPenComBadState, c.Status, c.PenComRequired)
	}
	if receiptID == "" {
		return ErrPenComRefRequired
	}
	c.PenComReceiptID = receiptID
	c.Status = StatusPenComSubmitted
	return nil
}

// RecordPenComDecision records PenCom's decision on the submitted
// application. Dual control: the recorder must differ from the internal
// maker-checker approver. Approval moves the claim to PENCOM_APPROVED
// (payable); rejection is terminal.
func (c *Claim) RecordPenComDecision(ref string, approved bool, decidedAt, recordedAt time.Time, recordedBy string) error {
	if c.Status != StatusPenComSubmitted {
		return fmt.Errorf("%w (status=%s)", ErrPenComBadState, c.Status)
	}
	if recordedBy == "" || recordedBy == c.ApprovedBy {
		return fmt.Errorf("%w: %q", ErrPenComDualControl, recordedBy)
	}
	if ref == "" {
		return ErrPenComRefRequired
	}
	c.PenComRef = ref
	c.PenComDecidedAt = decidedAt
	c.PenComRecordedBy = recordedBy
	if approved {
		c.Status = StatusPenComApproved
	} else {
		c.Status = StatusPenComRejected
	}
	return nil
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

// RequiresPenComApproval reports whether a benefit payout of amountKobo
// against an RSA holding balanceKobo is a depleted-RSA (en-bloc) case
// under PRA 2014 s.8(2): the payout would exhaust the RSA, so the claim
// is NOT covered by the PenCom delegated-approvals circular (1 Jun 2025)
// and must route through PenCom approval. amountKobo <= 0 means "full
// balance" and is always en-bloc.
func RequiresPenComApproval(amountKobo, balanceKobo money.Kobo) bool {
	if amountKobo <= 0 {
		return true
	}
	return amountKobo >= balanceKobo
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
// claim. Fail-closed (Wave 8 / G4): a claim that requires PenCom approval
// (PRA 2014 s.8(2)) cannot bind a payout until PENCOM_APPROVED.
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
	if !c.Payable() && c.BenefitClaimID == "" {
		return nil, fmt.Errorf("%w (status=%s)", ErrPenComApprovalRequired, c.Status)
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
	if c.Status == StatusApproved || c.Status == StatusPenComSubmitted || c.Status == StatusPenComApproved {
		e.mu.Unlock()
		return nil, ErrAlreadyApproved
	}
	if c.Status == StatusPenComRejected {
		e.mu.Unlock()
		return nil, fmt.Errorf("%w (PenCom rejected the application)", ErrPenComBadState)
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

// SubmitPenCom records that the s.8(2) approval application was lodged
// with PenCom via the PenCas channel (internal/pencomrails) and moves the
// claim to PENCOM_SUBMITTED. The channel call happens in the HTTP layer;
// this method only binds the rail's receipt. Idempotent on replay with the
// same receipt.
func (e *Engine) SubmitPenCom(tenantID, id, receiptID string) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		return nil, ErrNotFound
	}
	if err := c.SubmitPenCom(receiptID); err != nil {
		return nil, err
	}
	cp := *c
	return &cp, nil
}

// RecordPenComDecision records PenCom's decision on a submitted
// application (staff-recorded reference + decision date; dual control:
// the recorder must differ from the internal maker-checker approver).
// Publishes claim.decided after the lock releases.
func (e *Engine) RecordPenComDecision(tenantID, id, ref string, approved bool, decidedAt time.Time, recordedBy string) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		e.mu.Unlock()
		return nil, ErrNotFound
	}
	if err := c.RecordPenComDecision(ref, approved, decidedAt, time.Now().UTC(), recordedBy); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	cp := *c
	e.mu.Unlock()
	e.publish(claimEvent(events.TopicClaimDecided, &cp, recordedBy))
	return &cp, nil
}

// FlagDepletedRSA marks whether the claim's payout would exhaust the RSA
// (PRA 2014 s.8(2) en-bloc case). Set before the PenCom application is
// lodged so the application carries the flag; recomputation to the same
// value is idempotent.
func (e *Engine) FlagDepletedRSA(tenantID, id string, depleted bool) (*Claim, error) {
	if e == nil {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.claims[id]
	if !ok || c.TenantID != tenantID {
		return nil, ErrNotFound
	}
	c.DepletedRSA = depleted
	cp := *c
	return &cp, nil
}

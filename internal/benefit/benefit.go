// Package benefit implements FR-401 and SCM-06/07/08: benefit
// applications (lump sum, programmed withdrawal, annuity handoff,
// invalidity, death) with maker-checker approval, DB formula engine,
// 25% pre-retirement access rule, and custodian payment instructions.
package benefit

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/death"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

var (
	ErrNotFound            = errors.New("benefit: claim not found")
	ErrBadState            = errors.New("benefit: invalid state transition")
	ErrMakerChecker        = errors.New("benefit: approver must differ from submitter (maker-checker)")
	ErrEarlyAccessRule     = errors.New("benefit: 25% access requires age 50+ and retirement from employment")
	ErrInsufficientBalance = errors.New("benefit: member RSA balance insufficient for payout")
	ErrScheduleExceeded    = errors.New("benefit: programmed withdrawal amount exceeds schedule")
	// Wave 9 (G4 follow-up): depleted-RSA (en-bloc) payouts are NOT covered
	// by the PenCom delegated-approvals circular (1 Jun 2025) — PRA 2014
	// s.8(2) requires an explicit PenCom approval, recorded by staff under
	// dual control, before the payout may be instructed.
	ErrPenComApprovalRequired = errors.New("benefit: PenCom approval (PRA 2014 s.8(2)) required — payout would exhaust the RSA (en-bloc)")
	ErrPenComDualControl      = errors.New("benefit: PenCom decision recorder must differ from the internal approver (dual control)")
	ErrPenComRefRequired      = errors.New("benefit: PenCom decision reference is required")
)

// Payout clearing model (INT-05 money path):
//
//	InstructPayment: debit member-rsa:{rsaID} (liability), credit
//	    PAYOUT-CLEARING — funds earmarked for the custodian payout.
//	ConfirmPaid:     debit PAYOUT-CLEARING, credit PAYOUT-SETTLED —
//	    the clearing account nets to zero for every completed payout and
//	    PAYOUT-SETTLED accumulates cash released via the custodian.
//
// Both clearing accounts are credit-normal (Liability): a positive
// PAYOUT-CLEARING balance always means an instructed-but-unsettled payout.
const (
	PayoutClearingAccount = "PAYOUT-CLEARING"
	PayoutSettledAccount  = "PAYOUT-SETTLED"
)

// Ledger is the minimal posting surface the payout path needs. It matches
// the existing public API of *ledger.Ledger (New/Post/Reverse/Balance/
// accounts), so the shared engine — or the Postgres-backed repo injected
// at boot — satisfies it without change to this package.
type Ledger interface {
	OpenAccount(ledger.Account) error
	Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error)
	Balance(accountID string) money.Kobo
}

// RSAAccount derives the ledger account for a member RSA, mirroring the
// member-svc openMemberAccounts convention (member-rsa:{memberID}) so
// payout debits hit the same accounts contributions credit.
func RSAAccount(rsaID string) string { return "member-rsa:" + rsaID }

type ClaimType string

const (
	LumpSum              ClaimType = "LUMP_SUM"
	ProgrammedWithdrawal ClaimType = "PROGRAMMED_WITHDRAWAL"
	AnnuityHandoff       ClaimType = "ANNUITY_HANDOFF"
	Invalidity           ClaimType = "INVALIDITY"
	Death                ClaimType = "DEATH"
	EarlyAccess25        ClaimType = "EARLY_ACCESS_25" // SCM-07 Nigeria pre-retirement access
)

type ClaimState string

const (
	StateSubmitted         ClaimState = "SUBMITTED"
	StateDocsVerified      ClaimState = "DOCS_VERIFIED"
	StateApproved          ClaimState = "APPROVED"
	StateRejected          ClaimState = "REJECTED"
	StatePaymentInstructed ClaimState = "PAYMENT_INSTRUCTED"
	StatePaid              ClaimState = "PAID"
)

type Claim struct {
	ID             string     `json:"id"`
	TenantID       string     `json:"tenant_id"`
	RSAID          string     `json:"rsa_id"`
	Type           ClaimType  `json:"type"`
	Amount         money.Kobo `json:"amount_kobo"`
	State          ClaimState `json:"state"`
	SubmittedBy    string     `json:"submitted_by"`
	DecidedBy      string     `json:"decided_by,omitempty"`
	DecisionReason string     `json:"decision_reason,omitempty"`
	RuleVersion    string     `json:"rule_version"` // SCM-15
	CustodianRef   string     `json:"custodian_ref,omitempty"`
	TermMonths     int        `json:"term_months,omitempty"`     // PROGRAMMED_WITHDRAWAL term
	PaymentRef     string     `json:"payment_ref,omitempty"`     // custodian payment evidence
	LedgerEntryID  string     `json:"ledger_entry_id,omitempty"` // payout debit entry (idempotency key)
	SettleEntryID  string     `json:"settle_entry_id,omitempty"` // clearing-settlement entry
	SubmittedAt    time.Time  `json:"submitted_at"`
	DecidedAt      time.Time  `json:"decided_at,omitempty"`
	// Wave 13 (Track E, C4 48-hour benefits SLA): paid_at is the
	// decided→paid SLA leg anchor, stamped by ConfirmPaid. Zero for
	// claims paid before this field existed (snapshot payloads are
	// untouched — the zero value simply excludes them from the
	// decided→paid metric, documented in sla.go); new payments always
	// carry it. Nullable paid_at also lands on the SQL benefit_claim
	// table via db/migrations/0030_migration.sql for reporting parity.
	PaidAt time.Time `json:"paid_at,omitempty"`
	// Wave 9 (G4 follow-up) PenCom gate for depleted-RSA (en-bloc) payouts
	// (PRA 2014 s.8(2)): PenComRequired is set when InstructPayment detects
	// the payout would exhaust the RSA; the payout then stays blocked until
	// staff record PenCom's approval (reference + decision date; dual
	// control: recorder != internal approver) via RecordPenComDecision.
	// DEATH-type claims are exempt here — they carry their own PenCom stage
	// in internal/death (the death engine gates payout before this service
	// ever instructs it).
	PenComRequired   bool      `json:"pencom_required,omitempty"`
	PenComRef        string    `json:"pencom_ref,omitempty"`
	PenComDecidedAt  time.Time `json:"pencom_decided_at,omitempty"`
	PenComRecordedBy string    `json:"pencom_recorded_by,omitempty"`
}

type Service struct {
	mu     sync.Mutex
	claims map[string]*Claim
	seq    int
	ledger Ledger           // nil = legacy state-only mode (tests); injected at boot
	bus    events.Publisher // nil = no-op (SetBus)
	sink   persist.Sink     // nil = in-memory only (AttachSink)
}

func NewService() *Service { return &Service{claims: map[string]*Claim{}} }

// SetBus attaches the event backbone (nil-safe no-op). Submit emits
// claim.submitted and Decide emits claim.decided; envelopes carry claim
// IDs, types, kobo amounts and states only. Payment instruction and
// settlement are silent — they move money through the ledger, which
// already emits ledger.entry.posted.
func (s *Service) SetBus(b events.Publisher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bus = b
}

func claimEvent(topic string, c *Claim, actor string) events.Envelope {
	return events.New(topic, c.TenantID, c.ID, actor, map[string]any{
		"claim_id": c.ID, "rsa_id": c.RSAID, "type": string(c.Type),
		"amount_kobo": int64(c.Amount), "state": string(c.State),
	})
}

// AttachLedger injects the shared double-entry engine (in-process; the
// lead wires the Postgres-backed repo here at boot). Once attached,
// InstructPayment posts the payout debit and ConfirmPaid settles the
// clearing account. Lock ordering: Service.mu → Ledger's internal mutex
// only; the ledger never calls back into this package.
func (s *Service) AttachLedger(l Ledger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ledger = l
}

// Submit creates a claim. EarlyAccess25 enforces the configurable
// Nigeria rule (25% of balance, age ≥ 50) — SCM-07. ProgrammedWithdrawal
// (termMonths > 0) caps the periodic amount at the schedule computed from
// the RSA pot over the term (FR-403).
func (s *Service) Submit(tenantID, rsaID string, ct ClaimType, amount, rsaBalance money.Kobo,
	ageYears, termMonths int, ruleVersion, actor string) (*Claim, error) {
	if ct == EarlyAccess25 {
		if ageYears < 50 {
			return nil, ErrEarlyAccessRule
		}
		max := money.MulKobo(rsaBalance, 25, 100)
		if amount > max {
			return nil, fmt.Errorf("benefit: early access capped at 25%% (%s)", max.Naira())
		}
	}
	if ct == ProgrammedWithdrawal && termMonths > 0 {
		if max := ProgrammedWithdrawalSchedule(rsaBalance, termMonths); amount > max {
			return nil, fmt.Errorf("%w: periodic %s exceeds schedule %s over %d months",
				ErrScheduleExceeded, amount.Naira(), max.Naira(), termMonths)
		}
	}
	s.mu.Lock()
	s.seq++
	c := &Claim{
		ID: fmt.Sprintf("clm-%d", s.seq), TenantID: tenantID, RSAID: rsaID,
		Type: ct, Amount: amount, State: StateSubmitted, SubmittedBy: actor,
		TermMonths: termMonths, RuleVersion: ruleVersion, SubmittedAt: time.Now().UTC(),
	}
	s.claims[c.ID] = c
	persist.Save(s.sink, kindClaim, tenantID, c.ID, *c)
	bus := s.bus
	s.mu.Unlock()
	if bus != nil {
		bus.Publish(claimEvent(events.TopicClaimSubmitted, c, actor))
	}
	return c, nil
}

func (s *Service) VerifyDocs(id string) error {
	return s.transition(id, StateSubmitted, StateDocsVerified)
}

// Decide applies maker-checker (FR-401): approver ≠ submitter.
func (s *Service) Decide(id, approver string, approve bool, reason string) (*Claim, error) {
	s.mu.Lock()
	c, ok := s.claims[id]
	if !ok {
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	if c.State != StateSubmitted && c.State != StateDocsVerified {
		s.mu.Unlock()
		return nil, ErrBadState
	}
	if approver == c.SubmittedBy {
		s.mu.Unlock()
		return nil, ErrMakerChecker
	}
	c.DecidedBy = approver
	c.DecisionReason = reason
	c.DecidedAt = time.Now().UTC()
	if approve {
		c.State = StateApproved
	} else {
		c.State = StateRejected
	}
	snap := *c
	persist.Save(s.sink, kindClaim, c.TenantID, c.ID, snap)
	bus := s.bus
	s.mu.Unlock()
	if bus != nil {
		bus.Publish(claimEvent(events.TopicClaimDecided, &snap, approver))
	}
	return c, nil
}

// InstructPayment sends the custodian payment instruction (INT-05) and
// posts the real double-entry debit to the shared ledger:
//
//	debit  member-rsa:{rsaID}   (member liability reduced)
//	credit PAYOUT-CLEARING       (earmarked for the custodian payout)
//
// Fail-closed: the member RSA balance is validated first; insufficient
// funds return ErrInsufficientBalance and the claim stays APPROVED with
// nothing posted. Idempotent: repeating the call on an already-instructed
// claim is a no-op (the deterministic reference PAYOUT:{claimID} and the
// stored ledger entry ID prevent double-posting).
func (s *Service) InstructPayment(id, custodianRef string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.claims[id]
	if !ok {
		return ErrNotFound
	}
	if c.State == StatePaymentInstructed {
		return nil // idempotent replay: payout already instructed + posted
	}
	if c.State != StateApproved {
		return ErrBadState
	}
	if s.ledger != nil {
		if c.Amount <= 0 {
			return fmt.Errorf("benefit: payout amount must be positive")
		}
		acct := RSAAccount(c.RSAID)
		bal := s.ledger.Balance(acct)
		if bal < c.Amount {
			return fmt.Errorf("%w: have %s, need %s", ErrInsufficientBalance, bal.Naira(), c.Amount.Naira())
		}
		// Wave 9 (G4 follow-up): en-bloc PenCom gate. A payout that would
		// exhaust the RSA (amount >= live ledger balance, per the shared
		// s.8(2) detector) is NOT delegated — it is blocked fail-closed
		// until a staff-recorded PenCom approval clears it. DEATH-type
		// claims are exempt: they pass the death engine's own PenCom stage
		// (PENCOM_APPROVED) before this path ever runs.
		if c.Type != Death && death.RequiresPenComApproval(c.Amount, bal) {
			c.PenComRequired = true
			persist.Save(s.sink, kindClaim, c.TenantID, c.ID, *c)
			if c.PenComRef == "" {
				return fmt.Errorf("%w (amount %s, RSA balance %s)", ErrPenComApprovalRequired, c.Amount.Naira(), bal.Naira())
			}
			// Defence in depth: the recorded approval must have been made by
			// someone other than the internal approver (dual control is
			// already enforced at record time; re-check in case DecidedBy
			// changed after recording).
			if c.PenComRecordedBy == c.DecidedBy {
				return fmt.Errorf("%w: recorder %q approved the claim internally", ErrPenComDualControl, c.PenComRecordedBy)
			}
		}
		if err := s.ensurePayoutAccounts(c.TenantID); err != nil {
			return err
		}
		e, err := s.ledger.Post(c.TenantID, "benefit payout "+c.ID, "PAYOUT:"+c.ID, []ledger.Posting{
			{AccountID: acct, Debit: c.Amount},
			{AccountID: PayoutClearingAccount, Credit: c.Amount},
		})
		if err != nil {
			return err // fail-closed: claim stays APPROVED, no state flip
		}
		c.LedgerEntryID = e.ID
	}
	c.CustodianRef = custodianRef
	c.State = StatePaymentInstructed
	persist.Save(s.sink, kindClaim, c.TenantID, c.ID, *c)
	return nil
}

// RecordPenComDecision records PenCom's decision on a depleted-RSA
// (en-bloc) claim (PRA 2014 s.8(2), Wave 9 G4 follow-up). It mirrors the
// death-claim pattern: the claim must be internally APPROVED first, the
// decision carries PenCom's reference and decision date, and dual control
// requires the recorder to differ from the internal approver (DecidedBy).
// An approval opens the payout gate (InstructPayment); a rejection moves
// the claim to REJECTED (terminal). Idempotent: replaying the same
// reference by the same recorder is a no-op read-back.
func (s *Service) RecordPenComDecision(id, ref string, approved bool, decidedAt time.Time, recorder string) (*Claim, error) {
	s.mu.Lock()
	c, ok := s.claims[id]
	if !ok {
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	if c.State != StateApproved {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: PenCom decision requires an internally approved claim (state=%s)", ErrBadState, c.State)
	}
	if c.PenComRef != "" {
		if c.PenComRef == ref && c.PenComRecordedBy == recorder {
			cp := *c
			s.mu.Unlock()
			return &cp, nil // idempotent replay of the same decision
		}
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: PenCom decision already recorded (ref %s)", ErrBadState, c.PenComRef)
	}
	if recorder == "" || recorder == c.DecidedBy {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %q", ErrPenComDualControl, recorder)
	}
	if ref == "" {
		s.mu.Unlock()
		return nil, ErrPenComRefRequired
	}
	c.PenComRequired = true
	c.PenComRef = ref
	c.PenComDecidedAt = decidedAt
	c.PenComRecordedBy = recorder
	if !approved {
		c.State = StateRejected
		c.DecisionReason = "PenCom rejected the s.8(2) application (ref " + ref + ")"
	}
	snap := *c
	persist.Save(s.sink, kindClaim, c.TenantID, c.ID, snap)
	bus := s.bus
	s.mu.Unlock()
	if bus != nil {
		bus.Publish(claimEvent(events.TopicClaimDecided, &snap, recorder))
	}
	return c, nil
}

// ConfirmPaid records the custodian payment evidence, moves the claim to
// PAID and settles the clearing account so it always nets to zero for
// completed payouts:
//
//	debit  PAYOUT-CLEARING
//	credit PAYOUT-SETTLED      (cash released via the custodian)
func (s *Service) ConfirmPaid(id, paymentRef string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.claims[id]
	if !ok {
		return ErrNotFound
	}
	if c.State != StatePaymentInstructed {
		return ErrBadState
	}
	if s.ledger != nil {
		e, err := s.ledger.Post(c.TenantID, "benefit payout settled "+c.ID, "SETTLE:"+c.ID, []ledger.Posting{
			{AccountID: PayoutClearingAccount, Debit: c.Amount},
			{AccountID: PayoutSettledAccount, Credit: c.Amount},
		})
		if err != nil {
			return err // fail-closed: claim stays PAYMENT_INSTRUCTED
		}
		c.SettleEntryID = e.ID
	}
	c.PaymentRef = paymentRef
	c.PaidAt = time.Now().UTC()
	c.State = StatePaid
	persist.Save(s.sink, kindClaim, c.TenantID, c.ID, *c)
	return nil
}

// ensurePayoutAccounts opens the tenant payout clearing/settled accounts
// (idempotent; ErrAccountExist ignored), mirroring the member-svc
// openMemberAccounts convention.
func (s *Service) ensurePayoutAccounts(tenantID string) error {
	for _, a := range []ledger.Account{
		{ID: PayoutClearingAccount, TenantID: tenantID, Name: "Payout Clearing", Type: ledger.Liability, Currency: "NGN"},
		{ID: PayoutSettledAccount, TenantID: tenantID, Name: "Payout Settled", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := s.ledger.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return err
		}
	}
	return nil
}

func (s *Service) transition(id string, from, to ClaimState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.claims[id]
	if !ok {
		return ErrNotFound
	}
	if c.State != from {
		return ErrBadState
	}
	c.State = to
	persist.Save(s.sink, kindClaim, c.TenantID, c.ID, *c)
	return nil
}

// List returns a tenant's claims, newest first (staff work queue).
func (s *Service) List(tenantID string) []Claim {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Claim, 0, len(s.claims))
	for _, c := range s.claims {
		if tenantID == "" || c.TenantID == tenantID {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubmittedAt.After(out[j].SubmittedAt) })
	return out
}

func (s *Service) Get(id string) (*Claim, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.claims[id]
	return c, ok
}

// ProgrammedWithdrawalSchedule computes periodic payments from an
// approved pot over a term (FR-403 link).
func ProgrammedWithdrawalSchedule(pot money.Kobo, months int) money.Kobo {
	if months <= 0 {
		return 0
	}
	return money.Kobo(int64(pot) / int64(months))
}

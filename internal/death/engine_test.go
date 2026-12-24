package death

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

type fakeBus struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (f *fakeBus) Publish(e events.Envelope) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.envs = append(f.envs, e)
}

func (f *fakeBus) topics() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.envs))
	for _, e := range f.envs {
		out = append(out, e.Topic)
	}
	return out
}

func TestEngineLifecycle(t *testing.T) {
	e := NewEngine()
	bus := &fakeBus{}
	e.SetBus(bus)

	c, err := e.Submit("t1", "rsa-1", "Late Member", WillProbate, "nok-1", 50000000, "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == "" || c.TenantID != "t1" || c.Status != StatusSubmitted || c.AmountKobo != 50000000 {
		t.Fatalf("submitted: %+v", c)
	}
	// Tenant scoping: cross-tenant reads must not resolve.
	if _, ok := e.Get("t2", c.ID); ok {
		t.Fatal("cross-tenant get must not resolve")
	}
	if _, err := e.VerifyDocs("t2", c.ID, "ops1", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant verify: %v", err)
	}
	// Approval gated on docs + NOK KYC.
	if _, err := e.Approve("t1", c.ID, "checker1"); !errors.Is(err, ErrDocsNotVerified) {
		t.Fatalf("approve before docs: %v", err)
	}
	if _, err := e.VerifyDocs("t1", c.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	// Maker-checker: submitter cannot approve.
	if _, err := e.Approve("t1", c.ID, "maker1"); !errors.Is(err, ErrMakerChecker) {
		t.Fatalf("self-approve: %v", err)
	}
	got, err := e.Approve("t1", c.ID, "checker1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusApproved || got.ApprovedBy != "checker1" {
		t.Fatalf("approved: %+v", got)
	}
	// Re-approval rejected (payout idempotency guard).
	if _, err := e.Approve("t1", c.ID, "checker2"); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("re-approve: %v", err)
	}
	ts := bus.topics()
	if len(ts) != 2 || ts[0] != events.TopicClaimSubmitted || ts[1] != events.TopicClaimDecided {
		t.Fatalf("topics = %v, want [claim.submitted claim.decided]", ts)
	}
}

// TestRecordPayout covers the payout binding: idempotent replay with the
// same IDs, conflict on a second payout, tenant scoping — and the Wave-8
// (G4) fail-closed guard: no payout binds before PENCOM_APPROVED.
func TestRecordPayout(t *testing.T) {
	e := NewEngine()
	c, err := e.Submit("t1", "rsa-1", "Late Member", WillProbate, "nok-1", 100, "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.VerifyDocs("t1", c.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Approve("t1", c.ID, "checker1"); err != nil {
		t.Fatal(err)
	}
	// Payout blocked before the PenCom decision (PRA 2014 s.8(2)).
	if _, err := e.RecordPayout("t1", c.ID, "clm-0", "le-0"); !errors.Is(err, ErrPenComApprovalRequired) {
		t.Fatalf("payout before PenCom approval: %v", err)
	}
	// PenCom stage: submission, then decision (recorder != internal approver).
	if _, err := e.SubmitPenCom("t1", c.ID, "PC-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordPayout("t1", c.ID, "clm-0", "le-0"); !errors.Is(err, ErrPenComApprovalRequired) {
		t.Fatalf("payout while PENCOM_SUBMITTED: %v", err)
	}
	if _, err := e.RecordPenComDecision("t1", c.ID, "PENCOM-1", true, time.Now().UTC(), "ops2"); err != nil {
		t.Fatal(err)
	}
	got, err := e.RecordPayout("t1", c.ID, "clm-1", "le-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.BenefitClaimID != "clm-1" || got.LedgerEntryID != "le-1" {
		t.Fatalf("payout binding: %+v", got)
	}
	// Idempotent replay.
	if _, err := e.RecordPayout("t1", c.ID, "clm-1", "le-1"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	// A conflicting second payout is rejected (double-debit guard).
	if _, err := e.RecordPayout("t1", c.ID, "clm-2", "le-2"); err == nil {
		t.Fatal("conflicting payout must be rejected")
	}
	if _, err := e.RecordPayout("t2", c.ID, "clm-3", "le-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant record: %v", err)
	}
}

// TestPenComStage covers the Wave-8 (G4) PenCom approval stage state
// machine: gating, dual control, idempotent submission replay, rejection
// finality, and legacy (pre-delegation) backward compatibility.
func TestPenComStage(t *testing.T) {
	e := NewEngine()
	c, err := e.Submit("t1", "rsa-1", "Late Member", WillProbate, "nok-1", 0, "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if !c.PenComRequired {
		t.Fatal("post-delegation claims must require PenCom approval")
	}
	if c.Payable() {
		t.Fatal("new claim must not be payable")
	}
	// PenCom stage rejected before internal approval.
	if _, err := e.SubmitPenCom("t1", c.ID, "PC-1"); !errors.Is(err, ErrPenComBadState) {
		t.Fatalf("pencom-submit before approval: %v", err)
	}
	if _, err := e.VerifyDocs("t1", c.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Approve("t1", c.ID, "checker1"); err != nil {
		t.Fatal(err)
	}
	got, _ := e.Get("t1", c.ID)
	if got.Payable() {
		t.Fatal("internally approved claim must not be payable pre-PenCom")
	}
	// Receipt reference is mandatory; then idempotent replay is accepted.
	if _, err := e.SubmitPenCom("t1", c.ID, ""); !errors.Is(err, ErrPenComRefRequired) {
		t.Fatalf("pencom-submit without receipt: %v", err)
	}
	if _, err := e.SubmitPenCom("t1", c.ID, "PC-1"); err != nil {
		t.Fatal(err)
	}
	got, err = e.SubmitPenCom("t1", c.ID, "PC-1") // replay, same receipt
	if err != nil || got.Status != StatusPenComSubmitted {
		t.Fatalf("pencom-submit replay: %v %+v", err, got)
	}
	// A conflicting second submission is rejected.
	if _, err := e.SubmitPenCom("t1", c.ID, "PC-2"); !errors.Is(err, ErrPenComBadState) {
		t.Fatalf("conflicting pencom-submit: %v", err)
	}
	// Dual control: recorder must differ from the internal approver.
	if _, err := e.RecordPenComDecision("t1", c.ID, "REF-1", true, time.Now().UTC(), "checker1"); !errors.Is(err, ErrPenComDualControl) {
		t.Fatalf("pencom decision by internal approver: %v", err)
	}
	// Reference is mandatory.
	if _, err := e.RecordPenComDecision("t1", c.ID, "", true, time.Now().UTC(), "ops2"); !errors.Is(err, ErrPenComRefRequired) {
		t.Fatalf("pencom decision without ref: %v", err)
	}
	// Approval opens the payout gate.
	decided := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	got, err = e.RecordPenComDecision("t1", c.ID, "PENCOM-2026-1", true, decided, "ops2")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusPenComApproved || got.PenComRef != "PENCOM-2026-1" ||
		got.PenComRecordedBy != "ops2" || !got.PenComDecidedAt.Equal(decided) {
		t.Fatalf("pencom-approved claim: %+v", got)
	}
	if !got.Payable() {
		t.Fatal("PENCOM_APPROVED claim must be payable")
	}
	// The decision is final — no further PenCom transitions.
	if _, err := e.RecordPenComDecision("t1", c.ID, "REF-2", false, time.Now().UTC(), "ops3"); !errors.Is(err, ErrPenComBadState) {
		t.Fatalf("second pencom decision: %v", err)
	}
	// Re-approval after PenCom approval is rejected.
	if _, err := e.Approve("t1", c.ID, "checker2"); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("re-approve after pencom approval: %v", err)
	}

	// Depleted-RSA flag (PRA s.8(2) en-bloc): set before the application
	// is lodged, idempotent.
	if _, err := e.FlagDepletedRSA("t1", c.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ = e.Get("t1", c.ID)
	if !got.DepletedRSA {
		t.Fatal("depleted flag not set")
	}
	if _, err := e.FlagDepletedRSA("t2", c.ID, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant flag: %v", err)
	}

	// RequiresPenComApproval: en-bloc detection boundaries.
	if !RequiresPenComApproval(0, 500) {
		t.Fatal("amount 0 (full balance) is always en-bloc")
	}
	if !RequiresPenComApproval(500, 500) {
		t.Fatal("amount == balance is en-bloc")
	}
	if !RequiresPenComApproval(600, 500) {
		t.Fatal("amount > balance is en-bloc")
	}
	if RequiresPenComApproval(400, 500) {
		t.Fatal("partial payout is not en-bloc")
	}

	// Legacy (pre-delegation) claim: PenComRequired false stays payable on
	// internal approval alone.
	legacy := &Claim{RSA: "rsa-9", DeceasedName: "Old Case", DocType: WillProbate,
		Status: StatusSubmitted, SubmittedBy: "m", SubmittedAt: time.Now().UTC()}
	if err := legacy.VerifyDocs("ops", true); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Approve("chk"); err != nil {
		t.Fatal(err)
	}
	if !legacy.Payable() {
		t.Fatal("legacy claim must remain payable on internal approval")
	}

	// Rejection is terminal.
	e2 := NewEngine()
	c2, _ := e2.Submit("t1", "rsa-2", "Late Member", LetterOfAdmin, "nok-2", 0, "m1")
	_, _ = e2.VerifyDocs("t1", c2.ID, "ops1", true)
	_, _ = e2.Approve("t1", c2.ID, "checker1")
	_, _ = e2.SubmitPenCom("t1", c2.ID, "PC-9")
	got2, err := e2.RecordPenComDecision("t1", c2.ID, "PENCOM-2026-2", false, time.Now().UTC(), "ops2")
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != StatusPenComRejected || got2.Payable() {
		t.Fatalf("rejected claim: %+v", got2)
	}
	if _, err := e2.Approve("t1", c2.ID, "checker2"); !errors.Is(err, ErrPenComBadState) {
		t.Fatalf("approve after rejection: %v", err)
	}
	if _, err := e2.RecordPayout("t1", c2.ID, "clm", "le"); !errors.Is(err, ErrPenComApprovalRequired) {
		t.Fatalf("payout on rejected claim: %v", err)
	}
}

func TestEngineListAndDocTypes(t *testing.T) {
	e := NewEngine()
	if _, err := e.Submit("t1", "rsa-1", "X", DocType(42), "", 0, "m1"); !errors.Is(err, ErrBadDocType) {
		t.Fatalf("bad doc type: %v", err)
	}
	c1, _ := e.Submit("t1", "rsa-1", "A", WillProbate, "nok-1", 0, "m1")
	_, _ = e.Submit("t1", "rsa-2", "B", LetterOfAdmin, "nok-2", 0, "m1")
	_, _ = e.Submit("t2", "rsa-3", "C", LetterOfAdmin, "nok-3", 0, "m1")
	if n := len(e.List("t1", "")); n != 2 {
		t.Fatalf("list t1 = %d, want 2", n)
	}
	if _, err := e.VerifyDocs("t1", c1.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	if n := len(e.List("t1", StatusDocsVerified)); n != 1 {
		t.Fatalf("list DOCS_VERIFIED = %d, want 1", n)
	}
	// Nil-engine safety.
	var nilE *Engine
	if _, err := nilE.Submit("t1", "rsa", "X", WillProbate, "", 0, "m"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nil engine submit: %v", err)
	}
	if _, ok := nilE.Get("t1", "dcl-000001"); ok {
		t.Fatal("nil engine get must not resolve")
	}
	if nilE.List("t1", "") != nil {
		t.Fatal("nil engine list must be nil")
	}
	nilE.SetBus(nil) // must not panic
}

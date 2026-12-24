package benefit

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// fundedLedger opens the member RSA account (member-svc openMemberAccounts
// convention) and seeds it with a contribution-style posting.
func fundedLedger(t *testing.T, rsaID string, bal money.Kobo) *ledger.Ledger {
	t.Helper()
	lg := ledger.New()
	_ = lg.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = lg.OpenAccount(ledger.Account{ID: RSAAccount(rsaID), TenantID: "t1", Name: "RSA " + rsaID, Type: ledger.Liability, Currency: "NGN"})
	if _, err := lg.Post("t1", "contribution 2024-01", "seed", []ledger.Posting{
		{AccountID: "custody-cash", Debit: bal},
		{AccountID: RSAAccount(rsaID), Credit: bal},
	}); err != nil {
		t.Fatal(err)
	}
	return lg
}

func approve(t *testing.T, s *Service, rsaID string, amount money.Kobo) *Claim {
	t.Helper()
	c, err := s.Submit("t1", rsaID, LumpSum, amount, money.NGN(5000000), 55, 0, "rules://ng/pencom/benefit-splits@PRA2014-s7", "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(c.ID, "checker1", true, "ok"); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMakerCheckerEnforced(t *testing.T) {
	s := NewService()
	c, err := s.Submit("t1", "rsa-1", LumpSum, money.NGN(1000000), money.NGN(5000000), 55, 0, "rules://ng/pencom/benefit-splits@PRA2014-s7", "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(c.ID, "maker1", true, "self-approve"); err != ErrMakerChecker {
		t.Fatalf("expected maker-checker error, got %v", err)
	}
	if _, err := s.Decide(c.ID, "checker1", true, "ok"); err != nil {
		t.Fatal(err)
	}
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPaid(c.ID, "PAY-1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	if got.State != StatePaid {
		t.Fatalf("state %s", got.State)
	}
}

func TestEarlyAccess25Rule(t *testing.T) {
	s := NewService()
	if _, err := s.Submit("t1", "rsa-1", EarlyAccess25, money.NGN(100000), money.NGN(1000000), 45, 0, "v", "u"); err != ErrEarlyAccessRule {
		t.Fatal("age 45 must be rejected")
	}
	if _, err := s.Submit("t1", "rsa-1", EarlyAccess25, money.NGN(300000), money.NGN(1000000), 51, 0, "v", "u"); err == nil {
		t.Fatal("over 25% must be rejected")
	}
	if _, err := s.Submit("t1", "rsa-1", EarlyAccess25, money.NGN(250000), money.NGN(1000000), 51, 0, "v", "u"); err != nil {
		t.Fatalf("valid 25%% access rejected: %v", err)
	}
}

func TestProgrammedWithdrawal(t *testing.T) {
	if ProgrammedWithdrawalSchedule(money.NGN(235100000/100), 240) <= 0 {
		t.Fatal("schedule should be positive")
	}
}

func TestProgrammedWithdrawalScheduleValidation(t *testing.T) {
	s := NewService()
	// Pot ₦1,200,000 over 12 months → ₦100,000/month max.
	if _, err := s.Submit("t1", "rsa-1", ProgrammedWithdrawal, money.NGN(100001), money.NGN(1200000), 60, 12, "v", "u"); !errors.Is(err, ErrScheduleExceeded) {
		t.Fatalf("over-schedule amount must be rejected, got %v", err)
	}
	if _, err := s.Submit("t1", "rsa-1", ProgrammedWithdrawal, money.NGN(100000), money.NGN(1200000), 60, 12, "v", "u"); err != nil {
		t.Fatalf("in-schedule amount rejected: %v", err)
	}
}

// TestPayoutMovesMoney asserts the full money path: instruct debits the
// member RSA and credits clearing; confirm settles clearing to zero.
func TestPayoutMovesMoney(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(500000))
	s := NewService()
	s.AttachLedger(lg)

	c := approve(t, s, "rsa-1", money.NGN(200000))
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); err != nil {
		t.Fatal(err)
	}
	if got := lg.Balance(RSAAccount("rsa-1")); got != money.NGN(300000) {
		t.Fatalf("member balance after debit = %s, want ₦300,000.00", got.Naira())
	}
	if got := lg.Balance(PayoutClearingAccount); got != money.NGN(200000) {
		t.Fatalf("clearing after instruct = %s, want ₦200,000.00", got.Naira())
	}
	got, _ := s.Get(c.ID)
	if got.LedgerEntryID == "" {
		t.Fatal("claim must record the payout ledger entry ID")
	}

	if err := s.ConfirmPaid(c.ID, "PAY-EVIDENCE-1"); err != nil {
		t.Fatal(err)
	}
	if got := lg.Balance(PayoutClearingAccount); got != 0 {
		t.Fatalf("clearing must net to zero after confirm, got %s", got.Naira())
	}
	if got := lg.Balance(PayoutSettledAccount); got != money.NGN(200000) {
		t.Fatalf("settled = %s, want ₦200,000.00", got.Naira())
	}
	if got, _ := s.Get(c.ID); got.State != StatePaid {
		t.Fatalf("state %s", got.State)
	}
}

func TestInstructInsufficientBalanceFailsClosed(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(100000))
	s := NewService()
	s.AttachLedger(lg)

	c := approve(t, s, "rsa-1", money.NGN(200000))
	err := s.InstructPayment(c.ID, "PFC-REF-1")
	if !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("expected ErrInsufficientBalance, got %v", err)
	}
	if got, _ := s.Get(c.ID); got.State != StateApproved {
		t.Fatalf("claim must stay APPROVED on failed instruct, got %s", got.State)
	}
	if n := len(lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("no payout entry must be posted, entries = %d", n)
	}
}

func TestDoubleInstructIsIdempotent(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(500000))
	s := NewService()
	s.AttachLedger(lg)

	c := approve(t, s, "rsa-1", money.NGN(200000))
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); err != nil {
		t.Fatalf("repeat instruct must be a no-op, got %v", err)
	}
	if n := len(lg.Entries()); n != 2 { // seed + one payout entry
		t.Fatalf("double instruct must not double-post, entries = %d", n)
	}
	if got := lg.Balance(RSAAccount("rsa-1")); got != money.NGN(300000) {
		t.Fatalf("member balance = %s, want ₦300,000.00", got.Naira())
	}
}

func TestConfirmBeforeInstructRejected(t *testing.T) {
	s := NewService()
	s.AttachLedger(fundedLedger(t, "rsa-1", money.NGN(500000)))
	c := approve(t, s, "rsa-1", money.NGN(200000))
	if err := s.ConfirmPaid(c.ID, "PAY-1"); err != ErrBadState {
		t.Fatalf("confirm before instruct must fail, got %v", err)
	}
}

// TestEnBlocPenComGate covers the Wave-9 G4 follow-up: a payout that would
// exhaust the RSA (amount == live ledger balance, per the shared s.8(2)
// en-bloc detector) is blocked with ErrPenComApprovalRequired until a
// staff-recorded PenCom approval (dual-controlled) clears it; non-en-bloc
// payouts are untouched.
func TestEnBlocPenComGate(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(500000))
	s := NewService()
	s.AttachLedger(lg)

	// En-bloc: claim amount equals the full RSA balance.
	c := approve(t, s, "rsa-1", money.NGN(500000))
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); !errors.Is(err, ErrPenComApprovalRequired) {
		t.Fatalf("en-bloc payout must be blocked, got %v", err)
	}
	got, _ := s.Get(c.ID)
	if !got.PenComRequired {
		t.Fatal("en-bloc detection must flag pencom_required")
	}
	if got.State != StateApproved {
		t.Fatalf("blocked claim must stay APPROVED, got %s", got.State)
	}
	if n := len(lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("blocked en-bloc payout must not post, entries = %d", n)
	}

	// Dual control: the internal approver may not record the decision.
	if _, err := s.RecordPenComDecision(c.ID, "PENCOM-2026-1", true, time.Now().UTC(), "checker1"); !errors.Is(err, ErrPenComDualControl) {
		t.Fatalf("recorder == approver must be rejected, got %v", err)
	}
	// Reference is mandatory.
	if _, err := s.RecordPenComDecision(c.ID, "", true, time.Now().UTC(), "ops2"); !errors.Is(err, ErrPenComRefRequired) {
		t.Fatalf("empty ref must be rejected, got %v", err)
	}
	// Staff-recorded approval (recorder != approver) opens the gate.
	if _, err := s.RecordPenComDecision(c.ID, "PENCOM-2026-1", true, time.Now().UTC(), "ops2"); err != nil {
		t.Fatal(err)
	}
	// Idempotent replay of the same decision.
	if _, err := s.RecordPenComDecision(c.ID, "PENCOM-2026-1", true, time.Now().UTC(), "ops2"); err != nil {
		t.Fatalf("decision replay must be a no-op, got %v", err)
	}
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); err != nil {
		t.Fatalf("instruct after PenCom approval: %v", err)
	}
	if got := lg.Balance(RSAAccount("rsa-1")); got != 0 {
		t.Fatalf("en-bloc payout must exhaust the RSA, got %s", got.Naira())
	}
}

// TestEnBlocPenComRejected: a PenCom rejection is terminal (claim REJECTED,
// no payout ever posts).
func TestEnBlocPenComRejected(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(500000))
	s := NewService()
	s.AttachLedger(lg)

	c := approve(t, s, "rsa-1", money.NGN(500000))
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); !errors.Is(err, ErrPenComApprovalRequired) {
		t.Fatalf("en-bloc payout must be blocked, got %v", err)
	}
	if _, err := s.RecordPenComDecision(c.ID, "PENCOM-2026-2", false, time.Now().UTC(), "ops2"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	if got.State != StateRejected {
		t.Fatalf("PenCom rejection must reject the claim, got %s", got.State)
	}
	if err := s.InstructPayment(c.ID, "PFC-REF-1"); !errors.Is(err, ErrBadState) {
		t.Fatalf("rejected claim must never pay out, got %v", err)
	}
	if n := len(lg.Entries()); n != 1 {
		t.Fatalf("rejected claim must not post, entries = %d", n)
	}
}

// TestDeathClaimExemptFromEnBlocGate: DEATH-type benefit claims carry their
// own PenCom stage (internal/death) and must not be double-gated here —
// the death engine already verified PENCOM_APPROVED before this payout.
func TestDeathClaimExemptFromEnBlocGate(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(500000))
	s := NewService()
	s.AttachLedger(lg)

	c, err := s.Submit("t1", "rsa-1", Death, money.NGN(500000), money.NGN(500000), 0, 0, "death-claim/v1", "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(c.ID, "checker1", true, "death claim dcl-1 approved"); err != nil {
		t.Fatal(err)
	}
	if err := s.InstructPayment(c.ID, "PFC-D1"); err != nil {
		t.Fatalf("death payout must not hit the general en-bloc gate: %v", err)
	}
	if got := lg.Balance(RSAAccount("rsa-1")); got != 0 {
		t.Fatalf("death full payout must exhaust the RSA, got %s", got.Naira())
	}
}

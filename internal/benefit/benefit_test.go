package benefit

import (
	"errors"
	"testing"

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

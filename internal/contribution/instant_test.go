package contribution

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func pendingTopup() InstantTopup {
	return InstantTopup{
		Reference: "inst-abc123", TenantID: "t1", MemberID: "p-1",
		Rail: "paystack", Amount: money.NGN(2500), Status: InstantPending,
		InitiatedAt: time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
	}
}

func TestInstantStorePutByReference(t *testing.T) {
	s := NewInstantStore()
	tp := pendingTopup()
	s.Put(tp, "key-1")
	if got, ok := s.ByReference("inst-abc123"); !ok || got.Status != InstantPending {
		t.Fatalf("ByReference = %+v, %v", got, ok)
	}
	if _, ok := s.ByReference("inst-nope"); ok {
		t.Fatal("unknown reference must miss")
	}
	// Duplicate Put keeps first write.
	dup := tp
	dup.Status = InstantFailed
	s.Put(dup, "key-1")
	if got, _ := s.ByReference("inst-abc123"); got.Status != InstantPending {
		t.Fatal("duplicate Put must not shift the record")
	}
}

func TestInstantStoreSettleConfirm(t *testing.T) {
	s := NewInstantStore()
	s.Put(pendingTopup(), "key-1")
	at := time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC)

	got, res := s.Settle("evt-1", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at)
	if res != ConfirmApplied || got.Status != InstantConfirmed {
		t.Fatalf("settle = %+v, %s", got, res)
	}
	if got.SettledAt == nil || !got.SettledAt.Equal(at) {
		t.Fatalf("settled_at = %v", got.SettledAt)
	}
	// The idempotency-key view sees the settled state too.
	if keyed, ok := s.Get("p-1", money.NGN(2500), "key-1"); !ok || keyed.Status != InstantConfirmed {
		t.Fatalf("keyed view = %+v, %v", keyed, ok)
	}

	// Replay of the same event id: duplicate no-op.
	if _, res := s.Settle("evt-1", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmDuplicate {
		t.Fatalf("event replay = %s", res)
	}
	// Same outcome under a new event id: duplicate (already terminal).
	if _, res := s.Settle("evt-2", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmDuplicate {
		t.Fatalf("same-outcome replay = %s", res)
	}
	// Opposite terminal state: conflict, never a flip.
	if got, res := s.Settle("evt-3", "inst-abc123", money.NGN(2500), InstantFailed, "chargeback", at); res != ConfirmConflict || got.Status != InstantConfirmed {
		t.Fatalf("opposite terminal = %+v, %s", got, res)
	}
}

func TestInstantStoreSettleFailClosed(t *testing.T) {
	s := NewInstantStore()
	s.Put(pendingTopup(), "key-1")
	at := time.Now().UTC()

	// Unknown reference.
	if _, res := s.Settle("evt-1", "inst-nope", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmUnknown {
		t.Fatalf("unknown ref = %s", res)
	}
	// Amount mismatch: conflict, nothing applied.
	if got, res := s.Settle("evt-2", "inst-abc123", money.NGN(9999), InstantConfirmed, "", at); res != ConfirmConflict || got.Status != InstantPending {
		t.Fatalf("amount mismatch = %+v, %s", got, res)
	}
	// The mismatched event id must NOT be burned — a corrected event with
	// the right amount still applies... but event ids are single-use, so a
	// NEW event id applies the confirmation.
	if _, res := s.Settle("evt-3", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmApplied {
		t.Fatalf("corrected event = %s", res)
	}
}

func TestInstantStoreSettleFailed(t *testing.T) {
	s := NewInstantStore()
	s.Put(pendingTopup(), "")
	at := time.Now().UTC()
	got, res := s.Settle("evt-1", "inst-abc123", money.NGN(2500), InstantFailed, "insufficient funds", at)
	if res != ConfirmApplied || got.Status != InstantFailed || got.FailureReason != "insufficient funds" {
		t.Fatalf("fail settle = %+v, %s", got, res)
	}
	// A later CONFIRMED event contradicts the terminal failure.
	if _, res := s.Settle("evt-2", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmConflict {
		t.Fatalf("confirm-after-fail = %s", res)
	}
}

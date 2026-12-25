package contribution

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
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

// ---- Wave 11 (Track A): durable write-through + boot restore ---------

// fakeInstantRepo is an in-memory InstantRepo for the round-trip and
// failure-injection tests (the Postgres implementation is
// internal/store.InstantRepo).
type fakeInstantRepo struct {
	rows    []InstantRecord
	saveErr error // injected persistence failure
}

func (f *fakeInstantRepo) Save(_ context.Context, rec InstantRecord) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	for i, r := range f.rows {
		if r.Topup.TenantID == rec.Topup.TenantID && r.Topup.Reference == rec.Topup.Reference {
			// Upsert, forward-only like InstantRepo.Save: the settle
			// state advances only from PENDING (a re-Put can never
			// flip a terminal row back); the first-write idempotency
			// key survives.
			if r.Topup.Status == InstantPending {
				r.Topup.Status = rec.Topup.Status
				r.Topup.SettledAt = rec.Topup.SettledAt
				r.Topup.FailureReason = rec.Topup.FailureReason
				if rec.EventID != "" {
					r.EventID = rec.EventID
				}
				f.rows[i] = r
			}
			return nil
		}
	}
	f.rows = append(f.rows, rec)
	return nil
}

func (f *fakeInstantRepo) GetByReference(_ context.Context, tenantID, reference string) (InstantRecord, bool, error) {
	for _, r := range f.rows {
		if r.Topup.TenantID == tenantID && r.Topup.Reference == reference {
			return r, true, nil
		}
	}
	return InstantRecord{}, false, nil
}

func (f *fakeInstantRepo) GetByIdempotencyKey(_ context.Context, memberID string, amount money.Kobo, key string) (InstantRecord, bool, error) {
	if key == "" {
		return InstantRecord{}, false, nil
	}
	for _, r := range f.rows {
		if r.Topup.MemberID == memberID && r.Topup.Amount == amount && r.IdempotencyKey == key {
			return r, true, nil
		}
	}
	return InstantRecord{}, false, nil
}

func (f *fakeInstantRepo) LoadAll(_ context.Context, tenantID string) ([]InstantRecord, error) {
	var out []InstantRecord
	for _, r := range f.rows {
		if r.Topup.TenantID == tenantID {
			out = append(out, r)
		}
	}
	return out, nil
}

// TestInstantStoreRestoreSettleAcrossRestart is the key Wave-11
// regression: a top-up initiated before a restart must still settle via
// the webhook path afterwards — save → fresh store instance (simulated
// restart) → Restore → Settle works, and the event replay anchor
// survives the restart too.
func TestInstantStoreRestoreSettleAcrossRestart(t *testing.T) {
	repo := &fakeInstantRepo{}
	at := time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC)

	// Pre-restart: initiation writes through.
	s1 := NewInstantStore()
	s1.AttachRepo(repo)
	s1.Put(pendingTopup(), "key-1")
	if len(repo.rows) != 1 {
		t.Fatalf("write-through rows = %d", len(repo.rows))
	}

	// Simulated restart: a fresh store rehydrates from the durable repo.
	s2 := NewInstantStore()
	s2.AttachRepo(repo)
	if err := s2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if got, ok := s2.ByReference("inst-abc123"); !ok || got.Status != InstantPending {
		t.Fatalf("restored top-up = %+v, %v", got, ok)
	}
	// The idempotency triple survived too — a replayed initiation after
	// the restart returns the same top-up.
	if got, ok := s2.Get("p-1", money.NGN(2500), "key-1"); !ok || got.Reference != "inst-abc123" {
		t.Fatalf("restored keyed view = %+v, %v", got, ok)
	}

	// The settlement webhook for the pre-restart top-up now applies
	// (previously 404 UNKNOWN_REFERENCE).
	got, res := s2.Settle("evt-1", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at)
	if res != ConfirmApplied || got.Status != InstantConfirmed {
		t.Fatalf("post-restart settle = %+v, %s", got, res)
	}
	// The settle state + replay anchor persisted.
	row, found, err := repo.GetByReference(context.Background(), "t1", "inst-abc123")
	if err != nil || !found || row.Topup.Status != InstantConfirmed || row.EventID != "evt-1" {
		t.Fatalf("persisted row = %+v, %v, %v", row, found, err)
	}

	// A second restart keeps the terminal state and the replay anchor.
	s3 := NewInstantStore()
	s3.AttachRepo(repo)
	if err := s3.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if _, res := s3.Settle("evt-1", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmDuplicate {
		t.Fatalf("post-restart event replay = %s", res)
	}
	// Opposite terminal outcome still conflicts after restore.
	if _, res := s3.Settle("evt-2", "inst-abc123", money.NGN(2500), InstantFailed, "chargeback", at); res != ConfirmConflict {
		t.Fatalf("post-restart opposite terminal = %s", res)
	}
}

// TestInstantStoreRestoreDBWins: rows the DB holds replace the in-memory
// entry under the same reference; in-memory entries the DB does not know
// are kept.
func TestInstantStoreRestoreDBWins(t *testing.T) {
	repo := &fakeInstantRepo{}
	at := time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC)
	settled := pendingTopup()
	settled.Status = InstantConfirmed
	settled.SettledAt = &at
	if err := repo.Save(context.Background(), InstantRecord{Topup: settled, IdempotencyKey: "key-1", EventID: "evt-1"}); err != nil {
		t.Fatal(err)
	}

	s := NewInstantStore()
	s.AttachRepo(repo)
	// Volatile state that contradicts the durable row, plus an
	// in-memory-only entry the DB never saw.
	s.Put(pendingTopup(), "key-1")
	other := pendingTopup()
	other.Reference = "inst-memory-only"
	s.Put(other, "key-2")

	if err := s.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	// DB-wins: the durable CONFIRMED row replaced the volatile PENDING.
	if got, _ := s.ByReference("inst-abc123"); got.Status != InstantConfirmed {
		t.Fatalf("DB-wins restore = %+v", got)
	}
	if got, _ := s.Get("p-1", money.NGN(2500), "key-1"); got.Status != InstantConfirmed {
		t.Fatalf("keyed view not synced = %+v", got)
	}
	// The in-memory-only entry is kept.
	if _, ok := s.ByReference("inst-memory-only"); !ok {
		t.Fatal("in-memory-only entry must survive restore")
	}
}

// TestInstantStoreRestoreNilRepoNoOp: no repo attached — Restore is a
// no-op and the store stays purely in-memory.
func TestInstantStoreRestoreNilRepoNoOp(t *testing.T) {
	s := NewInstantStore()
	s.Put(pendingTopup(), "key-1")
	if err := s.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.ByReference("inst-abc123"); !ok || got.Status != InstantPending {
		t.Fatalf("nil-repo restore shifted state = %+v, %v", got, ok)
	}
}

// TestInstantStoreWriteThroughNeverFatal: a failing repo reports via the
// persist.OnError-style hook but never breaks Put/Settle.
func TestInstantStoreWriteThroughNeverFatal(t *testing.T) {
	var hookErrs []error
	prevOnError := persist.OnError
	persist.OnError = func(err error) { hookErrs = append(hookErrs, err) }
	t.Cleanup(func() { persist.OnError = prevOnError })

	repo := &fakeInstantRepo{saveErr: errors.New("db down")}
	s := NewInstantStore()
	s.AttachRepo(repo)
	s.Put(pendingTopup(), "key-1") // must not panic/fail
	at := time.Now().UTC()
	if _, res := s.Settle("evt-1", "inst-abc123", money.NGN(2500), InstantConfirmed, "", at); res != ConfirmApplied {
		t.Fatalf("settle with failing repo = %s", res)
	}
	if len(hookErrs) != 2 {
		t.Fatalf("OnError hook calls = %d, want 2", len(hookErrs))
	}
	// In-memory state is authoritative despite the failed write-through.
	if got, _ := s.ByReference("inst-abc123"); got.Status != InstantConfirmed {
		t.Fatalf("state = %+v", got)
	}
}

package benefit

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
	"github.com/munisp/pfaengine/internal/persist/persisttest"
	"github.com/munisp/pfaengine/internal/store"
)

// Round-trip: claims at every lifecycle stage survive a restart with
// their status and ledger references; PAYOUT:{claimID} still resolves.
func TestPersistRoundTrip(t *testing.T) {
	lg := fundedLedger(t, "rsa-1", money.NGN(500000))
	sink := persisttest.New()
	s := NewService()
	s.AttachSink(sink)
	s.AttachLedger(lg)

	// Claim 1: full lifecycle to PAID.
	paid := approve(t, s, "rsa-1", money.NGN(200000))
	if err := s.InstructPayment(paid.ID, "PFC-REF-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPaid(paid.ID, "PAY-EVIDENCE-1"); err != nil {
		t.Fatal(err)
	}
	// Claim 2: parked mid-flight at PAYMENT_INSTRUCTED.
	instructed := approve(t, s, "rsa-1", money.NGN(100000))
	if err := s.InstructPayment(instructed.ID, "PFC-REF-2"); err != nil {
		t.Fatal(err)
	}
	// Claim 3: early state SUBMITTED.
	submitted, err := s.Submit("t1", "rsa-1", LumpSum, money.NGN(50000), money.NGN(5000000), 55, 0, "v1", "maker1")
	if err != nil {
		t.Fatal(err)
	}

	// Restart simulation: fresh service, same durable sink + ledger.
	s2 := NewService()
	s2.AttachSink(sink)
	s2.AttachLedger(lg)
	snaps, err := sink.LoadSnapshots(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 3 {
		t.Fatalf("expected 3 claim snapshots, got %d", len(snaps))
	}
	if err := s2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if err := s2.Restore(snaps); err != nil { // idempotent
		t.Fatal(err)
	}

	for id, want := range map[string]ClaimState{
		paid.ID:       StatePaid,
		instructed.ID: StatePaymentInstructed,
		submitted.ID:  StateSubmitted,
	} {
		c, ok := s2.Get(id)
		if !ok || c.State != want {
			t.Fatalf("claim %s: state %s ok=%v, want %s", id, c.State, ok, want)
		}
	}
	// Ledger references survived: the deterministic PAYOUT:{claimID}
	// reference still resolves against the (durable) journal.
	c, _ := s2.Get(paid.ID)
	if c.LedgerEntryID == "" || c.SettleEntryID == "" {
		t.Fatalf("ledger entry refs lost: %+v", c)
	}
	if !ledgerHasReference(lg, "PAYOUT:"+paid.ID) || !ledgerHasReference(lg, "SETTLE:"+paid.ID) {
		t.Fatalf("PAYOUT/SETTLE references for %s not resolvable", paid.ID)
	}
	// Idempotency survives the restart: re-instructing an already
	// instructed claim is a no-op (no double-posting).
	before := len(lg.Entries())
	if err := s2.InstructPayment(instructed.ID, "PFC-REF-2"); err != nil {
		t.Fatal(err)
	}
	if len(lg.Entries()) != before {
		t.Fatal("re-instruct after restore double-posted")
	}
	// New submissions after restore must not collide with restored IDs.
	c4, err := s2.Submit("t1", "rsa-1", LumpSum, money.NGN(5000), money.NGN(5000000), 55, 0, "v1", "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := s.Get(c4.ID); exists {
		t.Fatalf("claim ID collision after restore: %s", c4.ID)
	}
}

func ledgerHasReference(lg *ledger.Ledger, ref string) bool {
	for _, e := range lg.Entries() {
		if e.Reference == ref {
			return true
		}
	}
	return false
}

// Restore ignores foreign kinds.
func TestRestoreIgnoresForeignKinds(t *testing.T) {
	s := NewService()
	snaps := []persist.Snapshot{
		{Kind: "retiree.retiree", TenantID: "t1", EntityID: "rsa-1", Payload: []byte(`{"rsa_id":"rsa-1"}`)},
	}
	if err := s.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("rsa-1"); ok {
		t.Fatal("foreign kind leaked into claims")
	}
}

// Live-DB round-trip: SnapshotRepo (Postgres) write-through → restart
// simulation → status preserved. Gated on TEST_DATABASE_URL with
// db/migrations applied (0009_snapshots.sql).
func TestPersistLiveDB(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := store.NewSnapshotRepo(db)
	tenant := "benefit-live-" + time.Now().Format("20060102150405.000000000")

	s := NewService()
	s.AttachSink(repo)
	c, err := s.Submit(tenant, "rsa-live-1", LumpSum, money.NGN(100000), money.NGN(5000000), 55, 0, "v1", "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(c.ID, "checker1", true, "ok"); err != nil {
		t.Fatal(err)
	}

	// Restart simulation against the durable store.
	s2 := NewService()
	snaps, err := repo.LoadSnapshots(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if err := s2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	got, ok := s2.Get(c.ID)
	if !ok || got.State != StateApproved || got.Amount != c.Amount || got.RSAID != "rsa-live-1" {
		t.Fatalf("live round-trip mismatch: %+v ok=%v", got, ok)
	}
}

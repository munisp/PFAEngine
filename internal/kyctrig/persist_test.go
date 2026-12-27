package kyctrig

import (
	"context"
	"os"
	"testing"

	"github.com/munisp/pfaengine/internal/persist/persisttest"
	"github.com/munisp/pfaengine/internal/store"
)

// Snapshot round-trip: write-through to the in-memory sink, restart
// simulation (fresh engine + Restore), state must be identical and
// replayed events must still dedupe against the restored records.
func TestSnapshotRoundTrip(t *testing.T) {
	st := persisttest.New()
	eng, _, _, _, _, _ := newStack()
	eng.AttachSink(st)
	trigs, err := eng.Process(Event{Type: EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: "prs-1"})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	if _, err := eng.Ack("t1", trigs[0].ID, "staff-1", "triaging"); err != nil {
		t.Fatal(err)
	}
	eng.RunKYBRescreenSweep("t1") // writes the sweep watermark
	if st.Count(KindTrigger) == 0 || st.Count(KindSweep) == 0 {
		t.Fatalf("snapshots missing: triggers=%d sweeps=%d", st.Count(KindTrigger), st.Count(KindSweep))
	}

	// Restart: fresh engine rehydrated from the sink.
	eng2, _, _, _, _, _ := newStack()
	snaps, err := st.LoadSnapshots(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := eng2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	got, err := eng2.Get("t1", trigs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateAcked || got.AckedBy != "staff-1" || got.SessionID == "" || len(got.History) == 0 {
		t.Fatalf("restored trigger wrong: %+v", got)
	}
	// Replay after restart: same dedup key → same record, no duplicate.
	again, err := eng2.Process(Event{Type: EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: "prs-1"})
	if err != nil || len(again) != 1 || again[0].ID != trigs[0].ID {
		t.Fatalf("replay after restore = %v, %v", again, err)
	}
	if n := len(eng2.List("t1", "", "")); n != 1 {
		t.Fatalf("replay after restore duplicated: %d", n)
	}
	// Foreign kinds ignored.
	if err := eng2.Restore(nil); err != nil {
		t.Fatal(err)
	}
}

// Live: write-through against a real Postgres state_snapshot store
// (TEST_DATABASE_URL with db/migrations applied through 0009+). Proves
// restart durability and replay idempotency on the production persistence
// path, not just the in-memory fake.
func TestSnapshotRepoLiveDurability(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := store.NewSnapshotRepo(db)
	tenant := "kyctrig-live-" + t.Name()

	eng, _, _, _, _, _ := newStack()
	eng.AttachSink(repo)
	trigs, err := eng.Process(Event{Type: EventMemberRegistered, TenantID: tenant, SubjectKind: "MEMBER", SubjectID: "prs-live-1"})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	if _, err := eng.Ack(tenant, trigs[0].ID, "staff-live", ""); err != nil {
		t.Fatal(err)
	}

	// Restart: a second process-lifetime engine restores from Postgres.
	snaps, err := repo.LoadSnapshots(context.Background(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	eng2, _, _, _, _, _ := newStack()
	if err := eng2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	got, err := eng2.Get(tenant, trigs[0].ID)
	if err != nil || got.State != StateAcked {
		t.Fatalf("restored = %+v, %v", got, err)
	}
	// Replay idempotency on the live path: no new rows.
	again, err := eng2.Process(Event{Type: EventMemberRegistered, TenantID: tenant, SubjectKind: "MEMBER", SubjectID: "prs-live-1"})
	if err != nil || len(again) != 1 || again[0].ID != trigs[0].ID || again[0].State != StateAcked {
		t.Fatalf("live replay = %+v, %v", again, err)
	}
	if n := len(eng2.List(tenant, "", "")); n != 1 {
		t.Fatalf("live replay duplicated: %d", n)
	}
}

package retiree

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
	"github.com/munisp/pfaengine/internal/persist/persisttest"
	"github.com/munisp/pfaengine/internal/store"
)

// Round-trip: write-through to an in-memory sink, restart simulation
// (fresh Register + Restore), state must be identical and post-restore
// payroll IDs must not collide with restored ones.
func TestPersistRoundTrip(t *testing.T) {
	sink := persisttest.New()
	r := NewRegister()
	r.AttachSink(sink)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.Enroll("t1", "rsa-1", 15000000, "bank-1", now.AddDate(-1, 0, 0))
	r.Enroll("t1", "rsa-2", 20000000, "bank-2", now.AddDate(0, -14, 0)) // due: grace window
	r.Enroll("t1", "rsa-3", 10000000, "bank-3", now.AddDate(-2, 0, 0))  // way past grace: suspends
	if !r.SetNextOfKin("rsa-3", "nok-9") {
		t.Fatal("SetNextOfKin failed")
	}
	if !r.RecordLivenessEvidence("rsa-1", now) {
		t.Fatal("RecordLivenessEvidence failed")
	}
	dueSoon, suspended := r.Campaign("t1", now)
	if len(dueSoon) != 1 || dueSoon[0] != "rsa-2" || len(suspended) != 1 || suspended[0] != "rsa-3" {
		t.Fatalf("campaign: due=%v suspended=%v", dueSoon, suspended)
	}
	run := r.RunPayroll("t1", "2026-06", now)

	// Restart simulation: fresh engine rehydrated from the sink.
	r2 := NewRegister()
	snaps, err := sink.LoadSnapshots(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if got, want := normalize(r2.List("t1")), normalize(r.List("t1")); !reflect.DeepEqual(got, want) {
		t.Fatalf("retirees mismatch after restore:\n got %+v\nwant %+v", got, want)
	}
	rt, ok := r2.Get("rsa-3")
	if !ok || rt.Status != "SUSPENDED" || rt.NextOfKinID != "nok-9" {
		t.Fatalf("rsa-3 after restore: %+v ok=%v", rt, ok)
	}
	rt1, _ := r2.Get("rsa-1")
	if rt1.EvidenceRetainedUntil != now.AddDate(EvidenceRetentionYears, 0, 0) {
		t.Fatalf("evidence retention lost: %+v", rt1)
	}

	// Restore is idempotent and advances the payroll sequence.
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	run2 := r2.RunPayroll("t1", "2026-07", now)
	if run2.ID == run.ID {
		t.Fatalf("payroll ID collision after restore: %s", run2.ID)
	}

	// Restored engine campaigns identically (suspension state persisted).
	due2, susp2 := r2.Campaign("t1", now)
	if len(due2) != 1 || len(susp2) != 0 { // rsa-3 already SUSPENDED: no new suspension event
		t.Fatalf("restored campaign: due=%v suspended=%v", due2, susp2)
	}
}

// Foreign kinds are ignored by Restore.
func TestRestoreIgnoresForeignKinds(t *testing.T) {
	r := NewRegister()
	snaps := []persist.Snapshot{
		{Kind: "docslib.form", TenantID: "t1", EntityID: "x", Payload: json.RawMessage(`{"id":"x"}`)},
	}
	if err := r.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if got := r.List("t1"); len(got) != 0 {
		t.Fatalf("foreign kind leaked into register: %+v", got)
	}
}

// Live-DB round-trip: SnapshotRepo (Postgres) write-through → restart
// simulation → identical state. Gated on TEST_DATABASE_URL with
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
	tenant := "retiree-live-" + time.Now().Format("20060102150405.000000000")

	r := NewRegister()
	r.AttachSink(repo)
	now := time.Now().UTC()
	r.Enroll(tenant, "rsa-live-1", 12000000, "bank-x", now)
	r.RecordLiveness("rsa-live-1", now)
	r.RunPayroll(tenant, "2026-11", now)

	// Restart simulation against the durable store.
	r2 := NewRegister()
	snaps, err := repo.LoadSnapshots(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 snapshots, got %d", len(snaps))
	}
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if got, want := r2.List(tenant), r.List(tenant); !reflect.DeepEqual(normalize(got), normalize(want)) {
		t.Fatalf("live round-trip mismatch:\n got %+v\nwant %+v", got, want)
	}
}

func normalize(rs []Retiree) []Retiree {
	out := append([]Retiree(nil), rs...)
	sort.Slice(out, func(i, j int) bool { return out[i].RSAID < out[j].RSAID })
	return out
}

package main

// Wave 30 (Track B) live coverage (TEST_DATABASE_URL with db/migrations
// applied): the device first-seen trigger path against the real
// member_device registry (0042), trigger durability + replay idempotency
// through the real state_snapshot repo, and both sweeps through their
// exported run-functions on the live persistence path.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/kyctrig"
	"github.com/munisp/pfaengine/internal/store"
)

func liveStore(t *testing.T) *store.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// New device → exactly one trigger; repeat touch of the same device →
// none; a second NEW device → one more. Restart: a fresh engine restored
// from Postgres keeps the records and still dedupes the replay.
func TestDeviceFirstSeenTriggerLive(t *testing.T) {
	db := liveStore(t)
	d, _ := newKYCTestDeps()
	d.deviceRepo = store.NewDeviceRepo(db)
	d.kyctrig.AttachSink(store.NewSnapshotRepo(db))
	tenant := "t1"
	// Unique subject per run: member_device rows persist in the shared dev
	// database, so a fixed ID would make re-runs see dev-A as known.
	memberID := "prs-live-device-" + time.Now().Format("20060102150405.000000000")
	ctx := context.Background()

	d.registerDevice(ctx, tenant, memberID, "dev-A")
	trigs := d.kyctrig.List(tenant, kyctrig.StateOpen, memberID)
	if len(trigs) != 1 || trigs[0].Event != kyctrig.EventMemberDeviceChanged {
		t.Fatalf("first-seen trigger missing: %+v", trigs)
	}
	if trigs[0].CaseID == "" {
		t.Fatalf("no session active ⇒ expected lightweight case: %+v", trigs[0])
	}
	// Privacy: the trigger metadata must carry the hash, never the raw id.
	if trigs[0].Meta["device_hash"] == "" || trigs[0].Meta["device_hash"] == "dev-A" {
		t.Fatalf("raw device id leaked into trigger meta: %+v", trigs[0].Meta)
	}

	// Repeat observation of the same device: no new trigger.
	d.registerDevice(ctx, tenant, memberID, "dev-A")
	if n := len(d.kyctrig.List(tenant, "", memberID)); n != 1 {
		t.Fatalf("repeat touch re-fired: %d triggers", n)
	}
	// A second NEW device: exactly one more trigger.
	d.registerDevice(ctx, tenant, memberID, "dev-B")
	if n := len(d.kyctrig.List(tenant, "", memberID)); n != 2 {
		t.Fatalf("second device: %d triggers", n)
	}

	// Restart durability: fresh engine rehydrated from Postgres.
	snaps, err := store.NewSnapshotRepo(db).LoadSnapshots(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	d2, _ := newKYCTestDeps()
	d2.deviceRepo = store.NewDeviceRepo(db)
	if err := d2.kyctrig.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if n := len(d2.kyctrig.List(tenant, "", memberID)); n != 2 {
		t.Fatalf("restored triggers: %d", n)
	}
	// Replay idempotency after restart: re-touch dev-A → still nothing new.
	d2.registerDevice(ctx, tenant, memberID, "dev-A")
	if n := len(d2.kyctrig.List(tenant, "", memberID)); n != 2 {
		t.Fatalf("post-restart replay re-fired: %d", n)
	}
}

// Both sweeps via their exported run-functions on the live snapshot repo:
// idempotent re-runs and durable watermarks.
func TestSweepsLiveWatermark(t *testing.T) {
	db := liveStore(t)
	d, _ := newKYCTestDeps()
	repo := store.NewSnapshotRepo(db)
	d.kyctrig.AttachSink(repo)
	tenant := "t1"

	first := d.kyctrig.RunDocumentExpirySweep(tenant)
	second := d.kyctrig.RunDocumentExpirySweep(tenant)
	if second.Opened != 0 {
		t.Fatalf("doc-expiry re-run not idempotent: %+v → %+v", first, second)
	}
	k1 := d.kyctrig.RunKYBRescreenSweep(tenant)
	k2 := d.kyctrig.RunKYBRescreenSweep(tenant)
	if k2.Deltas != 0 || k2.Opened != 0 {
		t.Fatalf("kyb-rescreen re-run not idempotent: %+v → %+v", k1, k2)
	}

	// Watermarks persisted under kyctrig.sweep.
	snaps, err := repo.LoadSnapshots(context.Background(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	marks := 0
	for _, s := range snaps {
		if s.Kind == kyctrig.KindSweep {
			marks++
		}
	}
	if marks < 2 {
		t.Fatalf("sweep watermarks not persisted: %d", marks)
	}
}

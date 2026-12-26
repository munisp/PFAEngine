package store

// Wave 26 (ML-A5-H9 §6): Postgres round-trip for the member_device
// registry (0042) — Touch upsert semantics (first_seen monotonic,
// last_seen advancing), fail-open no-ops, and the LoadMember read.
// Live-DB coverage is gated on TEST_DATABASE_URL with db/migrations
// applied through 0042_device_capture.sql.

import (
	"context"
	"os"
	"testing"
	"time"
)

func openDeviceRepo(t *testing.T) (*DeviceRepo, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tenant := "dev-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the dev-repo- test-tenant
	// prefix, never real data.
	if _, err := db.sql.ExecContext(context.Background(),
		`DELETE FROM member_device WHERE tenant_id LIKE 'dev-repo-%'`); err != nil {
		t.Fatal(err)
	}
	return NewDeviceRepo(db), tenant
}

func TestDeviceRepoNilSafe(t *testing.T) {
	var repo *DeviceRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.Touch(ctx, "t", "m-1", "dev-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadMember(ctx, "t", "m-1"); err != nil || rows != nil {
		t.Fatalf("nil LoadMember = %v, %v", rows, err)
	}
}

func TestDeviceRepoTouchRoundTrip(t *testing.T) {
	repo, tenant := openDeviceRepo(t)
	ctx := context.Background()

	t0 := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	if err := repo.Touch(ctx, tenant, "m-1", "dev-a", t0); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadMember(ctx, tenant, "m-1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("LoadMember = %v, %v", rows, err)
	}
	if rows[0].DeviceID != "dev-a" || !rows[0].FirstSeen.Equal(t0) || !rows[0].LastSeen.Equal(t0) {
		t.Fatalf("first touch row = %+v", rows[0])
	}

	// A LATER observation advances last_seen only: first_seen never
	// ADVANCES (LEAST — a replayed touch can never reset the tenure
	// anchor to now and make an old device look new).
	t1, tEarly := t0.Add(48*time.Hour), t0.Add(-72*time.Hour)
	if err := repo.Touch(ctx, tenant, "m-1", "dev-a", t1); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadMember(ctx, tenant, "m-1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("LoadMember after re-touch = %v, %v", rows, err)
	}
	if !rows[0].FirstSeen.Equal(t0) {
		t.Fatalf("first_seen advanced: %v (want %v)", rows[0].FirstSeen, t0)
	}
	if !rows[0].LastSeen.Equal(t1) {
		t.Fatalf("last_seen did not advance: %v (want %v)", rows[0].LastSeen, t1)
	}
	// An EARLIER observation honestly regresses first_seen to the
	// earliest known sighting (LEAST), never inflating novelty.
	if err := repo.Touch(ctx, tenant, "m-1", "dev-a", tEarly); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadMember(ctx, tenant, "m-1")
	if err != nil || len(rows) != 1 || !rows[0].FirstSeen.Equal(tEarly) {
		t.Fatalf("earliest sighting not kept = %v, %v", rows, err)
	}
	if !rows[0].LastSeen.Equal(t1) {
		t.Fatalf("last_seen rewound: %v (want %v)", rows[0].LastSeen, t1)
	}

	// Fail-open: empty ids never create rows.
	if err := repo.Touch(ctx, tenant, "m-1", "", t1); err != nil {
		t.Fatal(err)
	}
	if err := repo.Touch(ctx, tenant, "", "dev-b", t1); err != nil {
		t.Fatal(err)
	}

	// A second device on the same member is a second row; members and
	// devices are tenant-scoped.
	if err := repo.Touch(ctx, tenant, "m-1", "dev-b", t1); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadMember(ctx, tenant, "m-1")
	if err != nil || len(rows) != 2 {
		t.Fatalf("two devices = %v, %v", rows, err)
	}
	if rows, err = repo.LoadMember(ctx, tenant, "m-other"); err != nil || len(rows) != 0 {
		t.Fatalf("unknown member = %v, %v", rows, err)
	}
}

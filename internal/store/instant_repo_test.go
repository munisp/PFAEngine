package store

// Wave 11 (Track A) instant top-up persistence: Postgres round-trip for
// InstantRepo (save/initiation -> settle upsert -> reads -> LoadAll) and
// the repo contract used by InstantStore.Restore. Live-DB coverage is
// gated on TEST_DATABASE_URL with db/migrations applied through
// 0022_instant_topup.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/money"
)

func openInstantRepo(t *testing.T) (*InstantRepo, string) {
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
	tenant := "inst-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the inst-repo- test-tenant
	// prefix, never real data. References are deterministic per tenant.
	if _, err := db.sql.ExecContext(context.Background(),
		`DELETE FROM instant_topup WHERE tenant_id LIKE 'inst-repo-%'`); err != nil {
		t.Fatal(err)
	}
	return NewInstantRepo(db), tenant
}

func instantRec(tenant, ref, key string) contribution.InstantRecord {
	return contribution.InstantRecord{
		Topup: contribution.InstantTopup{
			Reference: ref, TenantID: tenant, MemberID: "p-1",
			Rail: "paystack", Amount: money.NGN(2500), Status: contribution.InstantPending,
			InitiatedAt: time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
		},
		IdempotencyKey: key,
	}
}

func TestInstantRepoNilSafe(t *testing.T) {
	var repo *InstantRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.Save(ctx, instantRec("t", "inst-x", "k")); err != nil {
		t.Fatal(err)
	}
	if rec, found, err := repo.GetByReference(ctx, "t", "inst-x"); err != nil || found {
		t.Fatalf("nil GetByReference = %+v, %v, %v", rec, found, err)
	}
	if rec, found, err := repo.GetByIdempotencyKey(ctx, "p-1", money.NGN(2500), "k"); err != nil || found {
		t.Fatalf("nil GetByIdempotencyKey = %+v, %v, %v", rec, found, err)
	}
	if rows, err := repo.LoadAll(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadAll = %v, %v", rows, err)
	}
}

func TestInstantRepoRoundTrip(t *testing.T) {
	repo, tenant := openInstantRepo(t)
	ctx := context.Background()

	// Initiation write (PENDING, no event yet).
	rec := instantRec(tenant, tenant+"-ref-1", "key-1")
	if err := repo.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got, found, err := repo.GetByReference(ctx, tenant, tenant+"-ref-1")
	if err != nil || !found {
		t.Fatalf("GetByReference = %+v, %v, %v", got, found, err)
	}
	if got.Topup.Status != contribution.InstantPending || got.Topup.SettledAt != nil ||
		got.EventID != "" || got.IdempotencyKey != "key-1" ||
		got.Topup.Amount != money.NGN(2500) || !got.Topup.InitiatedAt.Equal(rec.Topup.InitiatedAt) {
		t.Fatalf("round-trip record = %+v", got)
	}
	// Unknown reference misses.
	if _, found, err = repo.GetByReference(ctx, tenant, "inst-nope"); err != nil || found {
		t.Fatalf("unknown ref = %v, %v", found, err)
	}

	// Idempotency triple read matches InstantStore.Get semantics.
	got2, found, err := repo.GetByIdempotencyKey(ctx, "p-1", money.NGN(2500), "key-1")
	if err != nil || !found || got2.Topup.Reference != tenant+"-ref-1" {
		t.Fatalf("GetByIdempotencyKey = %+v, %v, %v", got2, found, err)
	}
	// A different amount under the same key must NOT replay.
	if _, found, err = repo.GetByIdempotencyKey(ctx, "p-1", money.NGN(9999), "key-1"); err != nil || found {
		t.Fatalf("amount-shifted key = %v, %v", found, err)
	}
	// Empty key never matches.
	if _, found, err = repo.GetByIdempotencyKey(ctx, "p-1", money.NGN(2500), ""); err != nil || found {
		t.Fatalf("empty key = %v, %v", found, err)
	}

	// Settle upsert (CONFIRMED + event id + settled_at; key preserved).
	at := time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC)
	settled := rec
	settled.Topup.Status = contribution.InstantConfirmed
	settled.Topup.SettledAt = &at
	settled.EventID = "evt-1"
	settled.IdempotencyKey = "" // Settle write-through carries no key
	if err := repo.Save(ctx, settled); err != nil {
		t.Fatal(err)
	}
	got3, found, err := repo.GetByReference(ctx, tenant, tenant+"-ref-1")
	if err != nil || !found {
		t.Fatalf("post-settle GetByReference = %+v, %v, %v", got3, found, err)
	}
	if got3.Topup.Status != contribution.InstantConfirmed || got3.EventID != "evt-1" ||
		got3.Topup.SettledAt == nil || !got3.Topup.SettledAt.Equal(at) ||
		got3.IdempotencyKey != "key-1" { // first-write key survives
		t.Fatalf("post-settle record = %+v", got3)
	}
	// created_at kept from the first insert.
	if !got3.Topup.InitiatedAt.Equal(rec.Topup.InitiatedAt) {
		t.Fatalf("created_at shifted: %v", got3.Topup.InitiatedAt)
	}

	// FAILED settle with reason on a second top-up.
	fail := instantRec(tenant, tenant+"-ref-2", "")
	fail.Topup.Status = contribution.InstantFailed
	fail.Topup.FailureReason = "card declined"
	fail.Topup.SettledAt = &at
	fail.EventID = "evt-2"
	if err := repo.Save(ctx, fail); err != nil {
		t.Fatal(err)
	}

	// LoadAll for boot restore: both rows, oldest first.
	rows, err := repo.LoadAll(ctx, tenant)
	if err != nil || len(rows) != 2 {
		t.Fatalf("LoadAll = %d rows, %v", len(rows), err)
	}
	if rows[0].Topup.Reference != tenant+"-ref-1" || rows[1].Topup.Reference != tenant+"-ref-2" {
		t.Fatalf("LoadAll order = %+v", rows)
	}
	if rows[1].Topup.Status != contribution.InstantFailed || rows[1].Topup.FailureReason != "card declined" {
		t.Fatalf("failed row = %+v", rows[1])
	}
	// Other tenants see nothing.
	if rows, err = repo.LoadAll(ctx, "inst-repo-nonexistent"); err != nil || len(rows) != 0 {
		t.Fatalf("cross-tenant LoadAll = %d rows, %v", len(rows), err)
	}
}

func TestInstantRepoSaveForwardOnly(t *testing.T) {
	repo, tenant := openInstantRepo(t)
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC)

	rec := instantRec(tenant, tenant+"-ref-f", "key-f")
	if err := repo.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	settled := rec
	settled.Topup.Status = contribution.InstantConfirmed
	settled.Topup.SettledAt = &at
	settled.EventID = "evt-1"
	if err := repo.Save(ctx, settled); err != nil {
		t.Fatal(err)
	}
	// A duplicate Put write-through (PENDING) against the terminal row
	// must be a no-op — the state machine never moves backwards.
	if err := repo.Save(ctx, instantRec(tenant, tenant+"-ref-f", "key-f")); err != nil {
		t.Fatal(err)
	}
	got, found, err := repo.GetByReference(ctx, tenant, tenant+"-ref-f")
	if err != nil || !found {
		t.Fatalf("GetByReference = %+v, %v, %v", got, found, err)
	}
	if got.Topup.Status != contribution.InstantConfirmed || got.EventID != "evt-1" ||
		got.IdempotencyKey != "key-f" {
		t.Fatalf("terminal row clobbered by re-save = %+v", got)
	}
}

func TestInstantRepoIdempotencyKeyUnique(t *testing.T) {
	repo, tenant := openInstantRepo(t)
	ctx := context.Background()
	// Same member + amount + key, different reference: the partial unique
	// index rejects the double-persist (first write wins — the route
	// re-derives the same reference from the same triple, so a divergent
	// reference under one triple is a bug the DB must refuse).
	if err := repo.Save(ctx, instantRec(tenant, tenant+"-ref-a", "dup-key")); err != nil {
		t.Fatal(err)
	}
	other := instantRec(tenant, tenant+"-ref-b", "dup-key")
	if err := repo.Save(ctx, other); err == nil {
		t.Fatal("duplicate idempotency triple under a new reference must be rejected")
	}
	// '' keys are exempt (no replay protection, random references).
	if err := repo.Save(ctx, instantRec(tenant, tenant+"-ref-c", "")); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, instantRec(tenant, tenant+"-ref-d", "")); err != nil {
		t.Fatal(err)
	}
}

func TestInstantRepoDeviceCapture(t *testing.T) {
	repo, tenant := openInstantRepo(t)
	ctx := context.Background()

	// Initiation WITH the optional client device id (Wave 26, 0042).
	rec := instantRec(tenant, tenant+"-ref-dev", "key-dev")
	rec.Topup.DeviceID = "dev-client-7"
	if err := repo.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got, found, err := repo.GetByReference(ctx, tenant, tenant+"-ref-dev")
	if err != nil || !found || got.Topup.DeviceID != "dev-client-7" {
		t.Fatalf("captured device = %+v, %v, %v", got, found, err)
	}

	// The settle write-through carries the device id from the in-memory
	// top-up, but even a device-less re-save must never clear the stored
	// capture (first-write-wins at the DB level).
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	settled := rec
	settled.Topup.DeviceID = ""
	settled.Topup.Status = contribution.InstantConfirmed
	settled.Topup.SettledAt = &at
	settled.EventID = "evt-dev"
	if err := repo.Save(ctx, settled); err != nil {
		t.Fatal(err)
	}
	got, found, err = repo.GetByReference(ctx, tenant, tenant+"-ref-dev")
	if err != nil || !found || got.Topup.DeviceID != "dev-client-7" {
		t.Fatalf("device capture clobbered by settle = %+v, %v, %v", got, found, err)
	}

	// Backfill-compat: rows without a device id read back NULL ('') —
	// the fail-open contract (pre-Wave-26 rows and clients that omit it).
	plain := instantRec(tenant, tenant+"-ref-nodev", "key-nodev")
	if err := repo.Save(ctx, plain); err != nil {
		t.Fatal(err)
	}
	got, found, err = repo.GetByReference(ctx, tenant, tenant+"-ref-nodev")
	if err != nil || !found || got.Topup.DeviceID != "" {
		t.Fatalf("device-less row = %+v, %v, %v", got, found, err)
	}
}

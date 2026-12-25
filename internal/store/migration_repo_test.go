package store

// Wave 13 (Track E) migration persistence: Postgres round-trip for
// MigrationRepo (batch upsert -> mapping rows -> merge decision ->
// LoadAll) and the rsa_merge_active_duplicate partial unique index.
// Live-DB coverage is gated on TEST_DATABASE_URL with db/migrations
// applied through 0030_migration.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/migration"
)

func openMigrationRepo(t *testing.T) (*MigrationRepo, string) {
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
	tenant := "mig-repo-" + time.Now().Format("20060102150405.000000000")
	return NewMigrationRepo(db), tenant
}

func TestMigrationRepoNilSafe(t *testing.T) {
	var repo *MigrationRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveBatch(ctx, migration.Batch{TenantID: "t", ID: "mig-1"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRow(ctx, migration.MapRow{TenantID: "t", BatchID: "mig-1", SourceRef: "S-1"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveMerge(ctx, migration.Merge{TenantID: "t", ID: "mrg-1"}); err != nil {
		t.Fatal(err)
	}
	bs, rs, ms, err := repo.LoadAll(ctx, "t")
	if err != nil || bs != nil || rs != nil || ms != nil {
		t.Fatalf("nil LoadAll = %v, %v, %v, %v", bs, rs, ms, err)
	}
}

func TestMigrationRepoRoundTrip(t *testing.T) {
	repo, tenant := openMigrationRepo(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Batch: create then upsert the apply stamp.
	b := migration.Batch{
		TenantID: tenant, ID: "mig-1", SourceSystem: "TRUSTFUND-LEGACY",
		Label: "Q3 book", Status: migration.BatchOpen, CreatedBy: "alice",
		CreatedAt: now,
	}
	if err := repo.SaveBatch(ctx, b); err != nil {
		t.Fatal(err)
	}
	b.Status = migration.BatchApplied
	b.RowsTotal, b.RowsApplied = 2, 2
	b.AppliedBy = "bob"
	b.AppliedAt = &now
	if err := repo.SaveBatch(ctx, b); err != nil {
		t.Fatal(err)
	}

	// Mapping rows: one applied with a PIN, one pending with NULL PIN.
	rowA := migration.MapRow{
		TenantID: tenant, BatchID: "mig-1", SourceRef: "TF-0001",
		MemberID: "m-1", RSAPIN: "PEN100", Status: migration.RowApplied,
		AppliedAt: &now,
	}
	if err := repo.SaveRow(ctx, rowA); err != nil {
		t.Fatal(err)
	}
	rowB := migration.MapRow{
		TenantID: tenant, BatchID: "mig-1", SourceRef: "TF-0002",
		MemberID: "m-2", Status: migration.RowPending,
	}
	if err := repo.SaveRow(ctx, rowB); err != nil {
		t.Fatal(err)
	}
	// Idempotent replay: same key overwrites, never duplicates.
	rowA.Error = "corrected"
	if err := repo.SaveRow(ctx, rowA); err != nil {
		t.Fatal(err)
	}

	// Merge decision: propose -> approve -> execute.
	m := migration.Merge{
		TenantID: tenant, ID: "mrg-1", PrimaryRSA: "PEN100",
		DuplicateRSA: "PEN100-DUP", Status: migration.MergeProposed,
		ProposedBy: "alice", ProposedAt: now,
	}
	if err := repo.SaveMerge(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Status = migration.MergeApproved
	m.ApprovedBy = "bob"
	m.ApprovedAt = &now
	if err := repo.SaveMerge(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Status = migration.MergeExecuted
	m.ExecutedAt = &now
	m.LedgerRef = "RSAMERGE:" + tenant + ":mrg-1"
	if err := repo.SaveMerge(ctx, m); err != nil {
		t.Fatal(err)
	}

	bs, rs, ms, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 1 {
		t.Fatalf("batches = %+v", bs)
	}
	gb := bs[0]
	if gb.Status != migration.BatchApplied || gb.AppliedBy != "bob" ||
		gb.AppliedAt == nil || gb.RowsApplied != 2 {
		t.Fatalf("batch = %+v", gb)
	}
	if len(rs) != 2 {
		t.Fatalf("rows = %+v", rs)
	}
	if rs[0].SourceRef != "TF-0001" || rs[0].RSAPIN != "PEN100" ||
		rs[0].Status != migration.RowApplied || rs[0].AppliedAt == nil ||
		rs[0].Error != "corrected" {
		t.Fatalf("row A = %+v", rs[0])
	}
	if rs[1].RSAPIN != "" || rs[1].AppliedAt != nil {
		t.Fatalf("row B (NULL pin) = %+v", rs[1])
	}
	if len(ms) != 1 {
		t.Fatalf("merges = %+v", ms)
	}
	gm := ms[0]
	if gm.Status != migration.MergeExecuted || gm.ApprovedBy != "bob" ||
		gm.ApprovedAt == nil || gm.ExecutedAt == nil ||
		gm.LedgerRef != "RSAMERGE:"+tenant+":mrg-1" {
		t.Fatalf("merge = %+v", gm)
	}

	// Tenant isolation: another tenant sees nothing.
	bs2, rs2, ms2, err := repo.LoadAll(ctx, tenant+"-other")
	if err != nil || len(bs2) != 0 || len(rs2) != 0 || len(ms2) != 0 {
		t.Fatalf("cross-tenant leak: %v %v %v %v", bs2, rs2, ms2, err)
	}
}

// TestMigrationRepoActiveDuplicateIndex asserts the partial unique index
// blocks a second ACTIVE merge for the same duplicate RSA at the DB
// level, and that terminal states do not block.
func TestMigrationRepoActiveDuplicateIndex(t *testing.T) {
	repo, tenant := openMigrationRepo(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	m1 := migration.Merge{
		TenantID: tenant, ID: "mrg-1", PrimaryRSA: "PEN100",
		DuplicateRSA: "PEN100-DUP", Status: migration.MergeProposed,
		ProposedBy: "alice", ProposedAt: now,
	}
	if err := repo.SaveMerge(ctx, m1); err != nil {
		t.Fatal(err)
	}
	m2 := m1
	m2.ID = "mrg-2"
	if err := repo.SaveMerge(ctx, m2); err == nil {
		t.Fatal("second ACTIVE merge for the duplicate RSA must violate the partial unique index")
	}
	// Rejecting the first frees the duplicate (terminal states exempt).
	m1.Status = migration.MergeRejected
	if err := repo.SaveMerge(ctx, m1); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveMerge(ctx, m2); err != nil {
		t.Fatalf("post-reject proposal must pass: %v", err)
	}
}

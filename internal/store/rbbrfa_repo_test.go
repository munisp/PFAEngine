package store

// Wave 15 (Track A) RBBRFA persistence: Postgres round-trip for
// RBBRFARepo (fund open/close upserts -> allocation/redemption inserts ->
// LoadAll, the contract rbbrfa.Engine.Restore consumes) plus the
// unique-(tenant, ref) allocation idempotency backstop. Live-DB coverage
// is gated on TEST_DATABASE_URL with db/migrations applied through
// 0033_rbbrfa.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/rbbrfa"
)

func openRBBRFARepo(t *testing.T) (*RBBRFARepo, string) {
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
	tenant := "rbbrfa-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the rbbrfa-repo- test-tenant
	// prefix, never real data.
	for _, q := range []string{
		`DELETE FROM bond_redemption WHERE tenant_id LIKE 'rbbrfa-repo-%'`,
		`DELETE FROM bond_allocation WHERE tenant_id LIKE 'rbbrfa-repo-%'`,
		`DELETE FROM bond_fund WHERE tenant_id LIKE 'rbbrfa-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewRBBRFARepo(db), tenant
}

func TestRBBRFARepoNilSafe(t *testing.T) {
	var repo *RBBRFARepo
	ctx := context.Background()
	if err := repo.SaveFund(ctx, rbbrfa.Fund{}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveAllocation(ctx, rbbrfa.Allocation{}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRedemption(ctx, rbbrfa.Redemption{}); err != nil {
		t.Fatal(err)
	}
	f, a, r, err := repo.LoadAll(ctx, "t-nil")
	if err != nil || f != nil || a != nil || r != nil {
		t.Fatalf("nil repo LoadAll: %v %v %v %v", f, a, r, err)
	}
}

func TestRBBRFARepoRoundTrip(t *testing.T) {
	repo, tenant := openRBBRFARepo(t)
	ctx := context.Background()
	opened := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)

	fund := rbbrfa.Fund{TenantID: tenant, EmployerID: "emp-state", Status: rbbrfa.FundOpen, OpenedAt: opened}
	if err := repo.SaveFund(ctx, fund); err != nil {
		t.Fatalf("SaveFund: %v", err)
	}
	alloc := rbbrfa.Allocation{
		TenantID: tenant, ID: "bal-1", EmployerID: "emp-state",
		Source: rbbrfa.SourceAppropriation, AmountKobo: money.NGN(4_000_000),
		AllocatedAt: opened.Add(time.Hour), Ref: "app-2026-q1",
		LedgerRef: "rbbrfa-alloc:" + tenant + "|app-2026-q1",
	}
	if err := repo.SaveAllocation(ctx, alloc); err != nil {
		t.Fatalf("SaveAllocation: %v", err)
	}
	redeem := rbbrfa.Redemption{
		TenantID: tenant, ID: "brd-1", EmployerID: "emp-state", MemberID: "m-9",
		AccruedRightRef: "acr-grant-42", AmountKobo: money.NGN(1_500_000),
		RedeemedAt: opened.Add(2 * time.Hour),
		LedgerRef:  "rbbrfa-redeem:" + tenant + "|brd-1",
	}
	if err := repo.SaveRedemption(ctx, redeem); err != nil {
		t.Fatalf("SaveRedemption: %v", err)
	}
	// Close the fund (zero-balance close is engine-side; the repo upserts
	// the status transition).
	closed := opened.Add(3 * time.Hour)
	fund.Status = rbbrfa.FundClosed
	fund.ClosedAt = &closed
	if err := repo.SaveFund(ctx, fund); err != nil {
		t.Fatalf("SaveFund (close): %v", err)
	}

	funds, allocs, redeems, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(funds) != 1 || funds[0].Status != rbbrfa.FundClosed || funds[0].ClosedAt == nil {
		t.Fatalf("fund round-trip wrong: %+v", funds)
	}
	if !funds[0].OpenedAt.Equal(opened) {
		t.Fatalf("opened_at drifted: %v", funds[0].OpenedAt)
	}
	if len(allocs) != 1 {
		t.Fatalf("allocation round-trip wrong: %+v", allocs)
	}
	ga := allocs[0]
	if ga.TenantID != alloc.TenantID || ga.ID != alloc.ID || ga.EmployerID != alloc.EmployerID ||
		ga.Source != alloc.Source || ga.AmountKobo != alloc.AmountKobo ||
		!ga.AllocatedAt.Equal(alloc.AllocatedAt) || ga.Ref != alloc.Ref || ga.LedgerRef != alloc.LedgerRef {
		t.Fatalf("allocation round-trip wrong: got %+v want %+v", ga, alloc)
	}
	if len(redeems) != 1 {
		t.Fatalf("redemption round-trip wrong: %+v", redeems)
	}
	gr := redeems[0]
	if gr.TenantID != redeem.TenantID || gr.ID != redeem.ID || gr.EmployerID != redeem.EmployerID ||
		gr.MemberID != redeem.MemberID || gr.AccruedRightRef != redeem.AccruedRightRef ||
		gr.AmountKobo != redeem.AmountKobo || !gr.RedeemedAt.Equal(redeem.RedeemedAt) ||
		gr.LedgerRef != redeem.LedgerRef {
		t.Fatalf("redemption round-trip wrong: got %+v want %+v", gr, redeem)
	}
}

func TestRBBRFARepoAllocationRefUnique(t *testing.T) {
	repo, tenant := openRBBRFARepo(t)
	ctx := context.Background()
	mk := func(id string) rbbrfa.Allocation {
		return rbbrfa.Allocation{
			TenantID: tenant, ID: id, EmployerID: "emp-x",
			Source: rbbrfa.SourceFAACISPO, AmountKobo: 100,
			AllocatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			Ref:         "dup-ref", LedgerRef: "rbbrfa-alloc:" + tenant + "|dup-ref",
		}
	}
	if err := repo.SaveAllocation(ctx, mk("bal-1")); err != nil {
		t.Fatal(err)
	}
	// The unique (tenant_id, ref) index backstops the engine's
	// idempotency-by-ref: a second row under a different id with the same
	// ref must be rejected by the database.
	if err := repo.SaveAllocation(ctx, mk("bal-2")); err == nil {
		t.Fatal("duplicate ref insert should violate bond_allocation_ref_uniq")
	}
	// A different tenant may reuse the same ref (unique is tenant-scoped).
	other := mk("bal-3")
	other.TenantID = tenant + "-other"
	if err := repo.SaveAllocation(ctx, other); err != nil {
		t.Fatalf("tenant-scoped ref uniqueness overreached: %v", err)
	}
}

func TestRBBRFARepoTenantIsolation(t *testing.T) {
	repo, tenant := openRBBRFARepo(t)
	ctx := context.Background()
	if err := repo.SaveFund(ctx, rbbrfa.Fund{
		TenantID: tenant, EmployerID: "emp-iso", Status: rbbrfa.FundOpen,
		OpenedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	f, a, r, err := repo.LoadAll(ctx, tenant+"-stranger")
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != 0 || len(a) != 0 || len(r) != 0 {
		t.Fatalf("tenant isolation broken: %d funds", len(f))
	}
}

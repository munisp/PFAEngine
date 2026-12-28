package store

// Wave 33 (Track 2) union micropension persistence: Postgres round-trip
// for CoopRepo (union upserts incl. suspend, roster upserts incl.
// pause/exit, WORM debit-run appends with ON CONFLICT idempotency, and
// the Load* contract coop.Engine.Restore consumes). Live-DB coverage is
// gated on TEST_DATABASE_URL with db/migrations applied through
// 0045_coop_unions.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/coop"
)

func openCoopRepo(t *testing.T) (*CoopRepo, string) {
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
	tenant := "coop-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the coop-repo- test-tenant
	// prefix, never real data. coop_debit_run is WORM: instead of DELETE
	// the uniqueness of the per-run tenant id above is the isolation (the
	// WORM table provably cannot be swept, and that is the point).
	for _, q := range []string{
		`DELETE FROM coop_member WHERE tenant_id LIKE 'coop-repo-%'`,
		// Only unions with no WORM debit runs can be removed (the FK and
		// the WORM trigger both enforce the history).
		`DELETE FROM coop_union u WHERE tenant_id LIKE 'coop-repo-%'
			AND NOT EXISTS (SELECT 1 FROM coop_debit_run r
				WHERE r.tenant_id = u.tenant_id AND r.union_id = u.id)`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewCoopRepo(db), tenant
}

func coopUnionFixture(tenant, id string) coop.Union {
	return coop.Union{
		TenantID: tenant, ID: id, Name: "Mile 12 Market Union",
		Sector: "MARKET_TRADERS", State: "Lagos", LGA: "Kosofe",
		AdminName: "Alhaji Musa", AdminPhone: "08011111111",
		Status:    coop.UnionActive,
		CreatedAt: time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC),
	}
}

func TestCoopRepoNilSafe(t *testing.T) {
	var repo *CoopRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveUnion(ctx, coopUnionFixture("t", "cu-1")); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadUnions(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadUnions = %v, %v", rows, err)
	}
	if err := repo.SaveMember(ctx, coop.Member{TenantID: "t", UnionID: "cu-1", MemberRef: "PEN-1"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadMembers(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadMembers = %v, %v", rows, err)
	}
	if err := repo.SaveRun(ctx, coop.DebitRun{TenantID: "t", UnionID: "cu-1", WeekStart: "2026-02-02", MemberRef: "PEN-1"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadRuns(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadRuns = %v, %v", rows, err)
	}
	// The nil path no-ops before validation (date parse happens only on
	// the live path).
	if err := NewCoopRepo(nil).SaveRun(ctx, coop.DebitRun{TenantID: "t", WeekStart: "not-a-date"}); err != nil {
		t.Fatal(err)
	}
}

func TestCoopRepoRoundTrip(t *testing.T) {
	repo, tenant := openCoopRepo(t)
	ctx := context.Background()

	// Union create + suspend upsert.
	u := coopUnionFixture(tenant, "cu-1")
	if err := repo.SaveUnion(ctx, u); err != nil {
		t.Fatal(err)
	}
	u.Status = coop.UnionSuspended
	if err := repo.SaveUnion(ctx, u); err != nil {
		t.Fatal(err)
	}
	unions, err := repo.LoadUnions(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(unions) != 1 || unions[0].Status != coop.UnionSuspended ||
		unions[0].Name != "Mile 12 Market Union" || unions[0].LGA != "Kosofe" {
		t.Fatalf("unions = %+v", unions)
	}

	// Member onboard + pause upsert.
	m := coop.Member{
		TenantID: tenant, UnionID: "cu-1", MemberRef: "PEN-001",
		WeeklyAmountKobo: 50000, Status: coop.MemberActive,
		JoinedAt:  time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveMember(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Status = coop.MemberPaused
	if err := repo.SaveMember(ctx, m); err != nil {
		t.Fatal(err)
	}
	members, err := repo.LoadMembers(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].Status != coop.MemberPaused ||
		members[0].WeeklyAmountKobo != 50000 {
		t.Fatalf("members = %+v", members)
	}

	// WORM debit run append; the repeat write is a no-op (idempotent
	// re-run), NOT an update — the original POSTED outcome survives.
	run := coop.DebitRun{
		TenantID: tenant, UnionID: "cu-1", WeekStart: "2026-02-02",
		MemberRef: "PEN-001", AmountKobo: 50000,
		LedgerRef: "coop:debit:cu-1:PEN-001:2026-02-02", Status: coop.DebitPosted,
		CreatedAt: time.Date(2026, 2, 2, 7, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	dup := run
	dup.Status = coop.DebitFailed
	dup.Reason = "attacker rewrite"
	if err := repo.SaveRun(ctx, dup); err != nil {
		t.Fatal(err)
	}
	runs, err := repo.LoadRuns(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Status != coop.DebitPosted || runs[0].Reason != "" ||
		runs[0].WeekStart != "2026-02-02" || runs[0].AmountKobo != 50000 {
		t.Fatalf("runs = %+v", runs)
	}

	// Out-of-band weekly amount is rejected by the DB CHECK (₦200 floor).
	bad := m
	bad.MemberRef = "PEN-BAD"
	bad.WeeklyAmountKobo = 100
	if err := repo.SaveMember(ctx, bad); err == nil {
		t.Fatal("CHECK constraint not enforced: ₦1 weekly amount accepted")
	}

	// Tenant isolation.
	if rows, err := repo.LoadUnions(ctx, tenant+"-other"); err != nil || len(rows) != 0 {
		t.Fatalf("cross-tenant unions = %v, %v", rows, err)
	}
}

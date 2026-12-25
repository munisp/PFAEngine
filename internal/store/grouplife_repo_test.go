package store

// Wave 12 (Track B) group-life persistence: Postgres round-trip for
// GroupLifeRepo (register -> supersede/verify/expire upserts -> LoadAll,
// the contract grouplife.Engine.Restore consumes) plus the
// AnnualEmolumentKobo payroll read for the 3x coverage check. Live-DB
// coverage is gated on TEST_DATABASE_URL with db/migrations applied
// through 0025_group_life.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/money"
)

func openGroupLifeRepo(t *testing.T) (*GroupLifeRepo, string) {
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
	tenant := "gl-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the gl-repo- test-tenant
	// prefix, never real data.
	for _, q := range []string{
		`DELETE FROM group_life_policy WHERE tenant_id LIKE 'gl-repo-%'`,
		`DELETE FROM contribution WHERE tenant_id LIKE 'gl-repo-%'`,
		`DELETE FROM contribution_schedule WHERE tenant_id LIKE 'gl-repo-%'`,
		`DELETE FROM employer WHERE tenant_id LIKE 'gl-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewGroupLifeRepo(db), tenant
}

func groupLifePolicy(tenant, id, employerID string) grouplife.Policy {
	return grouplife.Policy{
		TenantID: tenant, ID: id, EmployerID: employerID,
		InsurerName: "Leadway Assurance", InsurerLicence: "NAICOM-042",
		PolicyNumber: "GL-" + id, CoverageKobo: money.NGN(360_000_000),
		PremiumKobo: money.NGN(1_200_000), EmployeesCovered: 42,
		StartsOn:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresOn: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
		Status:    grouplife.Active,
		CreatedAt: time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
	}
}

func TestGroupLifeRepoNilSafe(t *testing.T) {
	var repo *GroupLifeRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.Save(ctx, groupLifePolicy("t", "glp-1", "emp-1")); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadAll(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadAll = %v, %v", rows, err)
	}
	if total, has, err := repo.AnnualEmolumentKobo(ctx, "t", "emp-1"); err != nil || has || total != 0 {
		t.Fatalf("nil AnnualEmolumentKobo = %v, %v, %v", total, has, err)
	}
}

func TestGroupLifeRepoRoundTrip(t *testing.T) {
	repo, tenant := openGroupLifeRepo(t)
	ctx := context.Background()

	// Registration write (ACTIVE).
	p1 := groupLifePolicy(tenant, "glp-1", "emp-1")
	if err := repo.Save(ctx, p1); err != nil {
		t.Fatal(err)
	}
	// Replacement registration supersedes: both rows persist (history).
	p2 := groupLifePolicy(tenant, "glp-2", "emp-1")
	p2.PolicyNumber = "GL-2026-NEW"
	if err := repo.Save(ctx, p2); err != nil {
		t.Fatal(err)
	}
	p1.Status = grouplife.Superseded
	p1.SupersededBy = p2.ID
	if err := repo.Save(ctx, p1); err != nil {
		t.Fatal(err)
	}
	// Staff verification of the ACTIVE certificate document.
	verifiedAt := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	p2.VerifiedBy = "staff-1"
	p2.VerifiedAt = &verifiedAt
	if err := repo.Save(ctx, p2); err != nil {
		t.Fatal(err)
	}

	rows, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("LoadAll = %d rows, want 2", len(rows))
	}
	if rows[0].ID != "glp-1" || rows[0].Status != grouplife.Superseded || rows[0].SupersededBy != "glp-2" {
		t.Fatalf("superseded row = %+v", rows[0])
	}
	if rows[1].ID != "glp-2" || rows[1].Status != grouplife.Active ||
		rows[1].VerifiedBy != "staff-1" || rows[1].VerifiedAt == nil ||
		!rows[1].VerifiedAt.Equal(verifiedAt) {
		t.Fatalf("verified row = %+v", rows[1])
	}
	if rows[1].CoverageKobo != money.NGN(360_000_000) || rows[1].PremiumKobo != money.NGN(1_200_000) {
		t.Fatalf("kobo round-trip = %+v", rows[1])
	}
	// Dates come back as the UTC calendar day they were written.
	if !rows[1].ExpiresOn.Equal(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("expires_on = %v", rows[1].ExpiresOn)
	}

	// Expiry transition persists (the sweep's write-through).
	p2.Status = grouplife.Expired
	p2.VerifiedBy, p2.VerifiedAt = "", nil // sweep must not clobber... verify persisted state instead
	p2.VerifiedBy = "staff-1"
	p2.VerifiedAt = &verifiedAt
	if err := repo.Save(ctx, p2); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if rows[1].Status != grouplife.Expired || rows[1].VerifiedBy != "staff-1" {
		t.Fatalf("expired row = %+v", rows[1])
	}

	// Tenant isolation.
	if rows, err := repo.LoadAll(ctx, tenant+"-other"); err != nil || len(rows) != 0 {
		t.Fatalf("cross-tenant LoadAll = %v, %v", rows, err)
	}
}

func TestGroupLifeRepoAnnualEmolument(t *testing.T) {
	repo, tenant := openGroupLifeRepo(t)
	ctx := context.Background()
	db := repo.db

	// No payroll rows at all: hasData=false (the route fails closed).
	if total, has, err := repo.AnnualEmolumentKobo(ctx, tenant, "emp-none"); err != nil || has || total != 0 {
		t.Fatalf("no data = %v, %v, %v", total, has, err)
	}

	// Seed the employer row (FK) plus two schedules: an older period and
	// the latest period; only the latest feeds the annualisation.
	empID := "emp-pay"
	if _, err := db.sql.ExecContext(ctx,
		`INSERT INTO employer (id, tenant_id, rc_number, name) VALUES ($1,$2,$3,$4)`,
		empID, tenant, "RC-GL-1", "Group Life Test Ltd"); err != nil {
		t.Fatal(err)
	}
	mkSchedule := func(id, period string, gross money.Kobo) {
		t.Helper()
		s := &contribution.Schedule{
			ID: id, TenantID: tenant, EmployerID: empID, Period: period,
			Status: contribution.SchedPosted,
			Lines: []contribution.Line{
				{RSAPIN: "PIN-1", Gross: gross, Employee: gross / 100 * 8, Employer: gross / 100 * 10},
				{RSAPIN: "PIN-2", Gross: gross, Employee: gross / 100 * 8, Employer: gross / 100 * 10},
			},
		}
		if err := db.InsertScheduleWithLines(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	mkSchedule(tenant+"-s-old", "2026-09", money.NGN(1_000_000))
	mkSchedule(tenant+"-s-new", "2026-10", money.NGN(500_000))

	// Latest period: 2 lines x ₦500k monthly gross = ₦1m; annual = 12x.
	total, has, err := repo.AnnualEmolumentKobo(ctx, tenant, empID)
	if err != nil || !has {
		t.Fatalf("AnnualEmolumentKobo = %v, %v, %v", total, has, err)
	}
	if want := money.NGN(500_000) * 2 * 12; total != want {
		t.Fatalf("total = %d, want %d (12x latest-period gross)", total, want)
	}
}

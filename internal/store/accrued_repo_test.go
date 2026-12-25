package store

// Wave 15 (Track B) accrued-rights persistence: Postgres round-trip for
// AccruedRepo (run upsert -> right upsert -> review/submit transitions ->
// redeem upsert -> LoadAll) and the repo contract used by
// accrued.Engine.Restore. Live-DB coverage is gated on TEST_DATABASE_URL
// with db/migrations applied through 0034_accrued.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/accrued"
	"github.com/munisp/pfaengine/internal/money"
)

func openAccruedRepo(t *testing.T) (*AccruedRepo, string) {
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
	tenant := "acr-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the acr-repo- test-tenant
	// prefix, never real data.
	for _, table := range []string{"accrued_right", "accrued_valuation_run"} {
		if _, err := db.sql.ExecContext(context.Background(),
			`DELETE FROM `+table+` WHERE tenant_id LIKE 'acr-repo-%'`); err != nil {
			t.Fatal(err)
		}
	}
	return NewAccruedRepo(db), tenant
}

func accruedTestParams() accrued.Params {
	return accrued.Params{
		AccrualRateMille:    20,
		SalaryEscalationBps: 1000,
		DiscountBps:         1500,
		RetirementAge:       60,
		LifeExpectancyYears: 75,
	}
}

func accruedTestRun(tenant, id string) accrued.Run {
	return accrued.Run{
		TenantID: tenant, ID: id, EmployerID: "emp-1",
		Params: accruedTestParams(), Status: accrued.StatusComputed,
		Members: 1, TotalAccruedKobo: money.Kobo(21_130_239),
		ComputedBy: "ada",
		ComputedAt: time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC),
		Notes:      "DB 2004 transition batch",
	}
}

func accruedTestRight(tenant, runID string) accrued.Right {
	return accrued.Right{
		TenantID: tenant, RunID: runID, MemberRef: "M-001",
		DOB:                      time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC),
		HireDate:                 time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
		TransitionDate:           time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		TerminalAnnualSalaryKobo: money.Kobo(12_000_000),
		ServiceYearsMille:        20_000,
		AnnualPensionKobo:        money.Kobo(4_800_000),
		AccruedKobo:              money.Kobo(21_130_239),
		Factors: accrued.Factors{
			AnnuityFactorMille:    10710,
			EscalationFactorMille: 6727,
			DiscountFactorMille:   61,
		},
	}
}

func TestAccruedRepoRoundTrip(t *testing.T) {
	repo, tenant := openAccruedRepo(t)
	ctx := context.Background()

	// Insert run + right; LoadAll returns them.
	run := accruedTestRun(tenant, "avr-1")
	if err := repo.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	right := accruedTestRight(tenant, run.ID)
	if err := repo.SaveRight(ctx, right); err != nil {
		t.Fatal(err)
	}
	runs, rights, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || len(rights) != 1 {
		t.Fatalf("LoadAll = %d runs, %d rights", len(runs), len(rights))
	}
	gotRun := runs[0]
	if gotRun.ID != run.ID || gotRun.Status != accrued.StatusComputed ||
		gotRun.Params != run.Params || gotRun.TotalAccruedKobo != run.TotalAccruedKobo ||
		gotRun.ReviewedAt != nil || gotRun.SubmittedAt != nil || gotRun.Notes != run.Notes {
		t.Fatalf("run round-trip = %+v", gotRun)
	}
	gotRight := rights[0]
	if gotRight != right {
		t.Fatalf("right round-trip = %+v, want %+v", gotRight, right)
	}

	// Lifecycle transitions upsert: review (dual-control stamps), then
	// submit (terminal).
	reviewedAt := time.Date(2025, 6, 2, 9, 0, 0, 0, time.UTC)
	run.Status = accrued.StatusReviewed
	run.ReviewedBy = "bello"
	run.ReviewedAt = &reviewedAt
	if err := repo.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	submittedAt := time.Date(2025, 6, 3, 9, 0, 0, 0, time.UTC)
	run.Status = accrued.StatusSubmitted
	run.SubmittedAt = &submittedAt
	if err := repo.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	runs, _, err = repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if runs[0].Status != accrued.StatusSubmitted || runs[0].ReviewedBy != "bello" ||
		runs[0].ReviewedAt == nil || runs[0].SubmittedAt == nil {
		t.Fatalf("lifecycle round-trip = %+v", runs[0])
	}

	// Terminal guard: a stale write-through cannot move a SUBMITTED run
	// backwards at the DB level.
	stale := run
	stale.Status = accrued.StatusComputed
	stale.ReviewedBy = ""
	stale.ReviewedAt = nil
	stale.SubmittedAt = nil
	if err := repo.SaveRun(ctx, stale); err != nil {
		t.Fatal(err)
	}
	runs, _, err = repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if runs[0].Status != accrued.StatusSubmitted || runs[0].ReviewedBy != "bello" {
		t.Fatalf("terminal guard failed: %+v", runs[0])
	}

	// Redemption upsert: redeemed_kobo advances, bounded by the CHECK.
	right.RedeemedKobo = 130_239
	if err := repo.SaveRight(ctx, right); err != nil {
		t.Fatal(err)
	}
	_, rights, err = repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if rights[0].RedeemedKobo != 130_239 {
		t.Fatalf("redeemed round-trip = %d", rights[0].RedeemedKobo)
	}
	// The DB CHECK is the last line of defence behind the engine's
	// fail-closed validation.
	over := right
	over.RedeemedKobo = right.AccruedKobo + 1
	if err := repo.SaveRight(ctx, over); err == nil {
		t.Fatal("over-redeem must violate the CHECK")
	}

	// Restore contract: a fresh engine rehydrates DB-wins from the repo.
	eng := accrued.NewEngine()
	eng.AttachRepo(repo)
	if err := eng.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	kobo, ok := eng.Outstanding(tenant, "emp-1")
	if !ok || kobo != 21_000_000 {
		t.Fatalf("restored outstanding = %d, %v; want 21000000, true", kobo, ok)
	}
}

func TestAccruedRepoNilSafe(t *testing.T) {
	var repo *AccruedRepo
	if err := repo.SaveRun(context.Background(), accruedTestRun("t", "avr-1")); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRight(context.Background(), accruedTestRight("t", "avr-1")); err != nil {
		t.Fatal(err)
	}
	runs, rights, err := repo.LoadAll(context.Background(), "t")
	if err != nil || runs != nil || rights != nil {
		t.Fatalf("nil repo LoadAll = %v, %v, %v", runs, rights, err)
	}
}

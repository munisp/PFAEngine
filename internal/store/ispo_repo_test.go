package store

// Wave 15 (Track C) ISPO persistence: Postgres round-trip for ISPORepo
// (register -> supersede/suspend/revoke upserts -> deduction execute /
// waive upserts -> Load*, the contract ispo.Engine.Restore consumes)
// plus the PeriodGrossKobo payroll read the SCHEDULE_LINKED derivation
// consumes. Live-DB coverage is gated on TEST_DATABASE_URL with
// db/migrations applied through 0035_ispo.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ispo"
)

func openISPORepo(t *testing.T) (*ISPORepo, string) {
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
	tenant := "ispo-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the ispo-repo- test-tenant
	// prefix, never real data.
	for _, q := range []string{
		`DELETE FROM ispo_deduction WHERE tenant_id LIKE 'ispo-repo-%'`,
		`DELETE FROM ispo_instrument WHERE tenant_id LIKE 'ispo-repo-%'`,
		`DELETE FROM contribution WHERE tenant_id LIKE 'ispo-repo-%'`,
		`DELETE FROM contribution_schedule WHERE tenant_id LIKE 'ispo-repo-%'`,
		`DELETE FROM employer WHERE tenant_id LIKE 'ispo-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewISPORepo(db), tenant
}

func ispoInstrument(tenant, id, employerID string) ispo.Instrument {
	return ispo.Instrument{
		TenantID: tenant, ID: id, EmployerID: employerID,
		IssuerRef: "SO-" + id, Kind: ispo.FixedAmount,
		AmountKobo:    koboPtr(150_000_00),
		Status:        ispo.Active,
		SignedOn:      time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EffectiveFrom: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
		RegisteredBy:  "registrar@pfa",
		CreatedAt:     time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
		UpdatedAt:     time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
	}
}

func TestISPORepoNilSafe(t *testing.T) {
	var repo *ISPORepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveInstrument(ctx, ispoInstrument("t", "ispo-1", "emp-1")); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadInstruments(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadInstruments = %v, %v", rows, err)
	}
	if err := repo.SaveDeduction(ctx, ispo.Deduction{TenantID: "t", InstrumentID: "ispo-1", Period: "2026-02"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadDeductions(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadDeductions = %v, %v", rows, err)
	}
	if gross, has, err := repo.PeriodGrossKobo(ctx, "t", "sch-1", "2026-02"); err != nil || has || gross != 0 {
		t.Fatalf("nil PeriodGrossKobo = %v, %v, %v", gross, has, err)
	}
}

func TestISPORepoRoundTrip(t *testing.T) {
	repo, tenant := openISPORepo(t)
	ctx := context.Background()

	// Registration write (ACTIVE FIXED_AMOUNT).
	inst := ispoInstrument(tenant, "ispo-1", "ondo-state")
	if err := repo.SaveInstrument(ctx, inst); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadInstruments(ctx, tenant)
	if err != nil || len(rows) != 1 {
		t.Fatalf("load = %v, %v", rows, err)
	}
	got := rows[0]
	if got.Kind != ispo.FixedAmount || got.AmountKobo == nil || *got.AmountKobo != 150_000_00 ||
		got.Status != ispo.Active || got.RegisteredBy != "registrar@pfa" || got.RevokedOn != nil {
		t.Fatalf("instrument = %+v", got)
	}

	// Supersede transition (REVOKED + revoked_on) upserts the same key.
	revDay := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	inst.Status = ispo.Revoked
	inst.RevokedOn = &revDay
	if err := repo.SaveInstrument(ctx, inst); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadInstruments(ctx, tenant)
	if err != nil || len(rows) != 1 || rows[0].Status != ispo.Revoked || rows[0].RevokedOn == nil {
		t.Fatalf("revoked = %+v, %v", rows, err)
	}

	// SCHEDULE_LINKED instrument: amount NULL, payroll ref set.
	linked := ispo.Instrument{
		TenantID: tenant, ID: "ispo-2", EmployerID: "ondo-state",
		IssuerRef: "SO-2", Kind: ispo.ScheduleLinked, PayrollScheduleRef: "sch-ondo",
		Status: ispo.Active, SignedOn: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EffectiveFrom: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
		CreatedAt:     time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
		UpdatedAt:     time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveInstrument(ctx, linked); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadInstruments(ctx, tenant)
	if err != nil || len(rows) != 2 {
		t.Fatalf("load2 = %v, %v", rows, err)
	}
	for _, r := range rows {
		if r.ID == "ispo-2" && (r.AmountKobo != nil || r.PayrollScheduleRef != "sch-ondo") {
			t.Fatalf("linked = %+v", r)
		}
	}

	// Deduction lifecycle: EXPECTED -> PARTIAL (execute) -> WAIVED.
	ded := ispo.Deduction{
		TenantID: tenant, InstrumentID: "ispo-1", Period: "2026-02",
		ExpectedKobo: 150_000_00, Status: ispo.Expected,
		CreatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveDeduction(ctx, ded); err != nil {
		t.Fatal(err)
	}
	execAt := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	ded.Status = ispo.Partial
	ded.ExecutedKobo = 60_000_00
	ded.ExecutedAt = &execAt
	ded.LedgerRef = "ispo:ondo-state|2026-02|ispo-1"
	if err := repo.SaveDeduction(ctx, ded); err != nil {
		t.Fatal(err)
	}
	ded.Status = ispo.Waived
	ded.WaivedBy = "ops@pfa"
	ded.ShortfallReason = "waived: FAAC allocation delayed"
	if err := repo.SaveDeduction(ctx, ded); err != nil {
		t.Fatal(err)
	}
	deds, err := repo.LoadDeductions(ctx, tenant)
	if err != nil || len(deds) != 1 {
		t.Fatalf("deductions = %v, %v", deds, err)
	}
	gd := deds[0]
	if gd.Status != ispo.Waived || gd.ExecutedKobo != 60_000_00 || gd.ExecutedAt == nil ||
		gd.LedgerRef == "" || gd.WaivedBy != "ops@pfa" || gd.ShortfallReason == "" {
		t.Fatalf("deduction = %+v", gd)
	}
}

func TestISPORepoPeriodGrossKobo(t *testing.T) {
	repo, tenant := openISPORepo(t)
	ctx := context.Background()

	// No payroll data → has=false (the engine fails closed).
	if gross, has, err := repo.PeriodGrossKobo(ctx, tenant, "sch-ondo", "2026-02"); err != nil || has || gross != 0 {
		t.Fatalf("empty gross = %v, %v, %v", gross, has, err)
	}

	// Seed an employer + one schedule with two contribution lines.
	if _, err := repo.db.sql.ExecContext(ctx,
		`INSERT INTO employer (tenant_id, id, rc_number, name) VALUES ($1,$2,$3,$4)`,
		tenant, "ondo-state", "RC-001", "Ondo State Government"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.sql.ExecContext(ctx,
		`INSERT INTO contribution_schedule (tenant_id, id, employer_id, period) VALUES ($1,$2,$3,$4)`,
		tenant, "sch-ondo", "ondo-state", "2026-02"); err != nil {
		t.Fatal(err)
	}
	for i, gross := range []int64{500_000_00, 700_000_00} {
		if _, err := repo.db.sql.ExecContext(ctx, `
			INSERT INTO contribution (tenant_id, id, schedule_id, rsa_pin, gross_kobo, employee_kobo, employer_kobo)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			tenant, "c-"+string(rune('1'+i)), "sch-ondo", "PIN-"+string(rune('1'+i)),
			gross, gross*8/100, gross*10/100); err != nil {
			t.Fatal(err)
		}
	}
	gross, has, err := repo.PeriodGrossKobo(ctx, tenant, "sch-ondo", "2026-02")
	if err != nil || !has || gross != 1_200_000_00 {
		t.Fatalf("gross = %v, %v, %v", gross, has, err)
	}
	// A different period has no data.
	if gross, has, err := repo.PeriodGrossKobo(ctx, tenant, "sch-ondo", "2026-03"); err != nil || has || gross != 0 {
		t.Fatalf("other period = %v, %v, %v", gross, has, err)
	}
}

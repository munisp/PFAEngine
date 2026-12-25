package store

// Wave 13 (Track D) autopay persistence: Postgres round-trip for
// AutopayRepo (plan upsert -> run record -> settle/fail upsert ->
// LoadAll) and the repo contract used by autopay.Engine.Restore.
// Live-DB coverage is gated on TEST_DATABASE_URL with db/migrations
// applied through 0029_autopay.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/autopay"
	"github.com/munisp/pfaengine/internal/money"
)

func openAutopayRepo(t *testing.T) (*AutopayRepo, string) {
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
	tenant := "ap-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the ap-repo- test-tenant
	// prefix, never real data.
	if _, err := db.sql.ExecContext(context.Background(),
		`DELETE FROM autopay_run WHERE tenant_id LIKE 'ap-repo-%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(context.Background(),
		`DELETE FROM autopay_plan WHERE tenant_id LIKE 'ap-repo-%'`); err != nil {
		t.Fatal(err)
	}
	return NewAutopayRepo(db), tenant
}

func autopayTestPlan(tenant, id string) autopay.Plan {
	wd := 1 // Monday
	return autopay.Plan{
		TenantID: tenant, ID: id, MemberID: "m-1",
		AmountKobo: money.NGN(500), Frequency: autopay.Weekly, Weekday: &wd,
		Rail: "paystack", RailRef: "tok-abc", Status: autopay.Active,
		NextRunOn: time.Date(2026, 1, 19, 0, 0, 0, 0, time.UTC),
		CreatedAt: time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC),
	}
}

func TestAutopayRepoNilSafe(t *testing.T) {
	var repo *AutopayRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SavePlan(ctx, autopayTestPlan("t", "ap-1")); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRun(ctx, autopay.Run{TenantID: "t", PlanID: "ap-1"}); err != nil {
		t.Fatal(err)
	}
	plans, runs, err := repo.LoadAll(ctx, "t")
	if err != nil || plans != nil || runs != nil {
		t.Fatalf("nil LoadAll = %v, %v, %v", plans, runs, err)
	}
}

func TestAutopayRepoRoundTrip(t *testing.T) {
	repo, tenant := openAutopayRepo(t)
	ctx := context.Background()

	// Plan save + upsert (pause transition keeps created_at, advances state).
	p := autopayTestPlan(tenant, "ap-1")
	if err := repo.SavePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Status = autopay.Paused
	p.FailCount = 2
	if err := repo.SavePlan(ctx, p); err != nil {
		t.Fatal(err)
	}

	// Run record (INITIATED) then the terminal MarkFailed upsert; a
	// duplicate re-save of the INITIATED state must not clobber the
	// terminal row (the DB-level state-machine guard).
	runOn := p.NextRunOn
	ru := autopay.Run{
		TenantID: tenant, PlanID: p.ID, RunOn: runOn,
		Status: autopay.RunInitiated, InstantRef: autopay.RunRef(p.ID, runOn),
		AmountKobo: p.AmountKobo, CreatedAt: time.Date(2026, 1, 19, 6, 11, 0, 0, time.UTC),
	}
	if err := repo.SaveRun(ctx, ru); err != nil {
		t.Fatal(err)
	}
	ru.Status = autopay.RunFailed
	ru.FailureReason = "RAIL_UNCONFIGURED: rail paystack not configured"
	if err := repo.SaveRun(ctx, ru); err != nil {
		t.Fatal(err)
	}
	stale := ru
	stale.Status = autopay.RunInitiated
	stale.FailureReason = ""
	if err := repo.SaveRun(ctx, stale); err != nil {
		t.Fatal(err)
	}

	plans, runs, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 {
		t.Fatalf("plans = %+v", plans)
	}
	gp := plans[0]
	if gp.Status != autopay.Paused || gp.FailCount != 2 || gp.RailRef != "tok-abc" ||
		gp.Weekday == nil || *gp.Weekday != 1 || gp.Monthday != nil {
		t.Fatalf("plan round-trip = %+v", gp)
	}
	if !gp.NextRunOn.Equal(p.NextRunOn) {
		t.Fatalf("next_run_on = %v, want %v", gp.NextRunOn, p.NextRunOn)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	gr := runs[0]
	if gr.Status != autopay.RunFailed || gr.FailureReason != "RAIL_UNCONFIGURED: rail paystack not configured" {
		t.Fatalf("terminal run survived stale re-save = %+v", gr)
	}
	if gr.InstantRef != autopay.RunRef(p.ID, runOn) || gr.AmountKobo != money.NGN(500) {
		t.Fatalf("run round-trip = %+v", gr)
	}

	// Tenant isolation: another tenant sees nothing.
	plans2, runs2, err := repo.LoadAll(ctx, tenant+"-other")
	if err != nil || len(plans2) != 0 || len(runs2) != 0 {
		t.Fatalf("cross-tenant leak = %v, %v, %v", plans2, runs2, err)
	}
}

func TestAutopayEngineRestoreFromRepo(t *testing.T) {
	repo, tenant := openAutopayRepo(t)
	ctx := context.Background()

	eng := autopay.NewEngine()
	eng.AttachRepo(repo)
	p, err := eng.CreatePlan(tenant, autopay.CreatePlanInput{
		MemberID: "m-1", AmountKobo: money.NGN(100),
		Frequency: autopay.Daily, Rail: "opay",
	}, time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.RecordRun(tenant, p.ID, p.NextRunOn, p.AmountKobo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.MarkSettled(tenant, p.ID, p.NextRunOn, time.Date(2026, 1, 16, 8, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	// A fresh engine restores the durable state DB-wins.
	eng2 := autopay.NewEngine()
	eng2.AttachRepo(repo)
	if err := eng2.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	got, ok := eng2.Plan(tenant, p.ID)
	if !ok || got.LastRunAt == nil || got.Status != autopay.Active {
		t.Fatalf("restored plan = %+v, %v", got, ok)
	}
	run, ok := eng2.Run(tenant, p.ID, p.NextRunOn)
	if !ok || run.Status != autopay.RunSettled {
		t.Fatalf("restored run = %+v, %v", run, ok)
	}
	// The restored id counter keeps new plan ids collision-free.
	p2, err := eng2.CreatePlan(tenant, autopay.CreatePlanInput{
		MemberID: "m-2", AmountKobo: money.NGN(200),
		Frequency: autopay.Monthly, Monthday: intPtr(15), Rail: "nip",
	}, time.Date(2026, 1, 20, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if p2.ID == p.ID {
		t.Fatalf("post-restore id collision: %q", p2.ID)
	}
}

func intPtr(v int) *int { return &v }

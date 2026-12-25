package store

// Wave 13 (Track F) annuity persistence: Postgres round-trip for
// AnnuityRepo (quote upsert -> schedule upsert -> run record -> paid/fail
// upsert -> LoadAll) and the repo contract used by
// annuity.Engine.Restore. Live-DB coverage is gated on TEST_DATABASE_URL
// with db/migrations applied through 0031_annuity.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/annuity"
	"github.com/munisp/pfaengine/internal/money"
)

func openAnnuityRepo(t *testing.T) (*AnnuityRepo, string) {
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
	tenant := "ann-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the ann-repo- test-tenant
	// prefix, never real data.
	for _, table := range []string{
		"withdrawal_schedule_run", "withdrawal_schedule", "annuity_quote",
	} {
		if _, err := db.sql.ExecContext(context.Background(),
			`DELETE FROM `+table+` WHERE tenant_id LIKE 'ann-repo-%'`); err != nil {
			t.Fatal(err)
		}
	}
	return NewAnnuityRepo(db), tenant
}

func annuityTestQuote(tenant, id string) annuity.AnnuityQuote {
	return annuity.AnnuityQuote{
		TenantID: tenant, ID: id, InsurerName: "AXA Mansard",
		InsurerLicence: "NAICOM-033", ProductName: "RetireSure",
		MinAge: 50, MaxAge: 70, Sex: annuity.SexAny, GuaranteeYears: 10,
		MonthlyPerMillion: money.Kobo(620_000), // ₦6,200/mo per ₦1m
		EffectiveFrom:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Status:            annuity.QuoteActive,
		CreatedAt:         time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
		UpdatedAt:         time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
	}
}

func annuityTestSchedule(tenant, id string) annuity.Schedule {
	return annuity.Schedule{
		TenantID: tenant, ID: id, MemberID: "m-1", Kind: annuity.FixedAmount,
		AmountKobo: koboPtr(money.NGN(50_000)), Monthday: 15, BankRef: "0123456789-GTB",
		Status:    annuity.ScheduleActive,
		NextRunOn: time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC),
		CreatedAt: time.Date(2026, 1, 20, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 1, 20, 9, 0, 0, 0, time.UTC),
	}
}

func koboPtr(v money.Kobo) *money.Kobo { return &v }

func TestAnnuityRepoNilSafe(t *testing.T) {
	var repo *AnnuityRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveQuote(ctx, annuityTestQuote("t", "aq-1")); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSchedule(ctx, annuityTestSchedule("t", "ws-1")); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRun(ctx, annuity.ScheduleRun{TenantID: "t", ScheduleID: "ws-1"}); err != nil {
		t.Fatal(err)
	}
	quotes, schedules, runs, err := repo.LoadAll(ctx, "t")
	if err != nil || quotes != nil || schedules != nil || runs != nil {
		t.Fatalf("nil LoadAll = %v, %v, %v, %v", quotes, schedules, runs, err)
	}
}

func TestAnnuityRepoRoundTrip(t *testing.T) {
	repo, tenant := openAnnuityRepo(t)
	ctx := context.Background()

	// Quote save + withdraw upsert (status transition keeps created_at).
	q := annuityTestQuote(tenant, "aq-1")
	if err := repo.SaveQuote(ctx, q); err != nil {
		t.Fatal(err)
	}
	q.Status = annuity.QuoteWithdrawn
	if err := repo.SaveQuote(ctx, q); err != nil {
		t.Fatal(err)
	}

	// Schedule save + pause upsert (fail_count transition).
	s := annuityTestSchedule(tenant, "ws-1")
	if err := repo.SaveSchedule(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.Status = annuity.SchedulePaused
	s.FailCount = 2
	if err := repo.SaveSchedule(ctx, s); err != nil {
		t.Fatal(err)
	}

	// Run record (INITIATED) then the terminal MarkFailed upsert; a
	// duplicate re-save of the INITIATED state must not clobber the
	// terminal row (the DB-level state-machine guard).
	runOn := s.NextRunOn
	ru := annuity.ScheduleRun{
		TenantID: tenant, ScheduleID: s.ID, RunOn: runOn, Period: "2026-02",
		Status: annuity.RunInitiated, LedgerRef: annuity.RunRef(s.ID, runOn),
		AmountKobo: *s.AmountKobo, CreatedAt: time.Date(2026, 2, 15, 6, 53, 0, 0, time.UTC),
	}
	if err := repo.SaveRun(ctx, ru); err != nil {
		t.Fatal(err)
	}
	ru.Status = annuity.RunFailed
	ru.FailureReason = "INSUFFICIENT_FUNDS: computed payout 5000000 kobo against RSA balance 0 kobo"
	if err := repo.SaveRun(ctx, ru); err != nil {
		t.Fatal(err)
	}
	stale := ru
	stale.Status = annuity.RunInitiated
	stale.FailureReason = ""
	if err := repo.SaveRun(ctx, stale); err != nil {
		t.Fatal(err)
	}

	quotes, schedules, runs, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(quotes) != 1 {
		t.Fatalf("quotes = %+v", quotes)
	}
	gq := quotes[0]
	if gq.Status != annuity.QuoteWithdrawn || gq.InsurerLicence != "NAICOM-033" ||
		gq.Sex != annuity.SexAny || gq.GuaranteeYears != 10 ||
		gq.MonthlyPerMillion != money.Kobo(620_000) || gq.EffectiveTo != nil {
		t.Fatalf("quote round-trip = %+v", gq)
	}
	if len(schedules) != 1 {
		t.Fatalf("schedules = %+v", schedules)
	}
	gs := schedules[0]
	if gs.Status != annuity.SchedulePaused || gs.FailCount != 2 ||
		gs.Kind != annuity.FixedAmount || gs.AmountKobo == nil ||
		*gs.AmountKobo != money.NGN(50_000) || gs.PctMille != nil ||
		gs.LastRunAt != nil || gs.Monthday != 15 || gs.BankRef != "0123456789-GTB" {
		t.Fatalf("schedule round-trip = %+v", gs)
	}
	if !gs.NextRunOn.Equal(s.NextRunOn) {
		t.Fatalf("next_run_on = %v, want %v", gs.NextRunOn, s.NextRunOn)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	gr := runs[0]
	if gr.Status != annuity.RunFailed ||
		gr.FailureReason != "INSUFFICIENT_FUNDS: computed payout 5000000 kobo against RSA balance 0 kobo" {
		t.Fatalf("terminal run survived stale re-save = %+v", gr)
	}
	if gr.LedgerRef != annuity.RunRef(s.ID, runOn) || gr.AmountKobo != money.NGN(50_000) ||
		gr.Period != "2026-02" {
		t.Fatalf("run round-trip = %+v", gr)
	}

	// Tenant isolation: another tenant sees nothing.
	quotes2, schedules2, runs2, err := repo.LoadAll(ctx, tenant+"-other")
	if err != nil || len(quotes2) != 0 || len(schedules2) != 0 || len(runs2) != 0 {
		t.Fatalf("cross-tenant leak = %v, %v, %v, %v", quotes2, schedules2, runs2, err)
	}
}

func TestAnnuityEngineRestoreFromRepo(t *testing.T) {
	repo, tenant := openAnnuityRepo(t)
	ctx := context.Background()

	eng := annuity.NewEngine()
	eng.AttachRepo(repo)
	now := time.Date(2026, 1, 20, 9, 0, 0, 0, time.UTC)
	q, err := eng.RegisterQuote(tenant, annuity.RegisterQuoteInput{
		InsurerName: "Leadway", InsurerLicence: "NAICOM-017", ProductName: "Pensure",
		MinAge: 50, MaxAge: 65, Sex: annuity.SexFemale,
		MonthlyPerMillion: money.Kobo(590_000), EffectiveFrom: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	s, err := eng.CreateSchedule(tenant, annuity.CreateScheduleInput{
		MemberID: "m-1", Kind: annuity.PctBalance, PctMille: intPtr(5),
		Monthday: 10, BankRef: "ref-1",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.RecordRun(tenant, s.ID, s.NextRunOn, money.NGN(25_000)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.MarkPaid(tenant, s.ID, s.NextRunOn, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// A fresh engine restores the durable state DB-wins.
	eng2 := annuity.NewEngine()
	eng2.AttachRepo(repo)
	if err := eng2.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	gq, ok := eng2.Quote(tenant, q.ID)
	if !ok || gq.Status != annuity.QuoteActive || gq.Sex != annuity.SexFemale {
		t.Fatalf("restored quote = %+v, %v", gq, ok)
	}
	gs, ok := eng2.Schedule(tenant, s.ID)
	if !ok || gs.Kind != annuity.PctBalance || gs.PctMille == nil || *gs.PctMille != 5 ||
		gs.LastRunAt == nil || gs.Status != annuity.ScheduleActive {
		t.Fatalf("restored schedule = %+v, %v", gs, ok)
	}
	gr, ok := eng2.Run(tenant, s.ID, s.NextRunOn)
	if !ok || gr.Status != annuity.RunPaid {
		t.Fatalf("restored run = %+v, %v", gr, ok)
	}
	// The restored id counters keep new ids collision-free.
	q2, err := eng2.RegisterQuote(tenant, annuity.RegisterQuoteInput{
		InsurerName: "AIICO", InsurerLicence: "NAICOM-009", ProductName: "AnnuityPlus",
		MinAge: 55, MaxAge: 75, Sex: annuity.SexAny,
		MonthlyPerMillion: money.Kobo(610_000), EffectiveFrom: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if q2.ID == q.ID {
		t.Fatalf("post-restore id collision: %q", q2.ID)
	}
	s2, err := eng2.CreateSchedule(tenant, annuity.CreateScheduleInput{
		MemberID: "m-2", Kind: annuity.FixedAmount, AmountKobo: koboPtr(money.NGN(10_000)),
		Monthday: 1, BankRef: "ref-2",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if s2.ID == s.ID {
		t.Fatalf("post-restore id collision: %q", s2.ID)
	}
}

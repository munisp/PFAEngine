package store

// Wave 10 APA KPI persistence: Postgres round trips for AgentRepo
// (activity log with ref idempotency + period filter, assessments with
// bps->per-mille conversion and gate-flag re-derivation, WORM commission
// ledger with kind). Live-DB coverage is gated on TEST_DATABASE_URL with
// db/migrations applied through 0021_apa_persistence.sql. All table keys
// are tenant-scoped, so the unique per-run test tenant isolates the test
// from any dirty state other tracks leave behind — no wipes needed (the
// commission ledger is WORM anyway).

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/money"
)

func openAgentRepo(t *testing.T) (*AgentRepo, *InnovateRepo, string) {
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
	tenant := "agent-repo-" + time.Now().Format("20060102150405.000000000")
	return NewAgentRepo(db), NewInnovateRepo(db), tenant
}

func TestAgentRepoNilSafe(t *testing.T) {
	var repo *AgentRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveActivity(ctx, agents.Activity{ID: "aga-1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveAssessment(ctx, agents.KPIAssessment{ID: "agk-1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveCommission(ctx, agents.Commission{ID: "agc-1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	acts, err := repo.LoadActivities(ctx, "t", "", "")
	if err != nil || acts != nil {
		t.Fatalf("nil LoadActivities = %v, %v", acts, err)
	}
	asms, err := repo.LoadAssessments(ctx, "t", "", "")
	if err != nil || asms != nil {
		t.Fatalf("nil LoadAssessments = %v, %v", asms, err)
	}
	comms, err := repo.ListCommissions(ctx, "t", "", "")
	if err != nil || comms != nil {
		t.Fatalf("nil ListCommissions = %v, %v", comms, err)
	}
}

func TestAgentRepoActivityRoundTrip(t *testing.T) {
	repo, _, tenant := openAgentRepo(t)
	ctx := context.Background()
	inQ4 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	outside := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC) // 2027-Q1

	rows := []agents.Activity{
		{ID: "aga-1", TenantID: tenant, AgentID: "agt-1", RSAID: "m-1",
			Kind: agents.ActivityEnrolment, At: inQ4, Ref: "ref-1"},
		{ID: "aga-2", TenantID: tenant, AgentID: "agt-1", RSAID: "m-1",
			Kind: agents.ActivityContribution, Amount: money.NGN(5000), At: inQ4, Ref: "ref-2"},
		{ID: "aga-3", TenantID: tenant, AgentID: "agt-2",
			Kind: agents.ActivityContingencyWithdrawal, At: outside},
	}
	for _, a := range rows {
		if err := repo.SaveActivity(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	// Ref idempotency: re-saving ref-1 (even under a new ID) is a no-op.
	dup := rows[0]
	dup.ID = "aga-9"
	if err := repo.SaveActivity(ctx, dup); err != nil {
		t.Fatal(err)
	}
	// ID idempotency without a ref.
	if err := repo.SaveActivity(ctx, rows[1]); err != nil {
		t.Fatal(err)
	}

	all, err := repo.LoadActivities(ctx, tenant, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("LoadActivities all = %d rows, want 3", len(all))
	}
	byAgent, err := repo.LoadActivities(ctx, tenant, "agt-1", "")
	if err != nil || len(byAgent) != 2 {
		t.Fatalf("LoadActivities agt-1 = %v, %v", byAgent, err)
	}
	if byAgent[0].Ref != "ref-1" || byAgent[1].Amount != money.NGN(5000) {
		t.Fatalf("activity rows = %+v", byAgent)
	}
	// Period filter scopes occurred_at to the quarter window.
	inWindow, err := repo.LoadActivities(ctx, tenant, "", "2026-Q4")
	if err != nil || len(inWindow) != 2 {
		t.Fatalf("LoadActivities 2026-Q4 = %v, %v", inWindow, err)
	}
	if _, err := repo.LoadActivities(ctx, tenant, "", "2026-11"); err == nil {
		t.Fatal("malformed period must error")
	}
}

func TestAgentRepoAssessmentRoundTrip(t *testing.T) {
	repo, _, tenant := openAgentRepo(t)
	ctx := context.Background()

	asm := agents.KPIAssessment{
		ID: "agk-1", TenantID: tenant, AgentID: "agt-1", Period: "2026-Q4",
		Observation: agents.KPIObservation{
			Enrolments: 25, EligibleBase: 25, Contributors: 10,
			ContributionRateBps: 4000, WithdrawalRateBps: 1001,
		},
		Band: agents.BandB, MultiplierBps: agents.MultiplierBandB,
		BonusPct:           agents.BonusPctBandB,
		ManagementFeesKobo: money.NGN(100000), BonusKobo: money.NGN(20000),
		AssessedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	if err := repo.SaveAssessment(ctx, asm); err != nil {
		t.Fatal(err)
	}
	// The (tenant, agent, period) unique key makes a repeat write a no-op.
	if err := repo.SaveAssessment(ctx, asm); err != nil {
		t.Fatal(err)
	}

	got, err := repo.LoadAssessments(ctx, tenant, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("LoadAssessments = %d rows, want 1", len(got))
	}
	g := got[0]
	if g.Band != agents.BandB || g.MultiplierBps != agents.MultiplierBandB ||
		g.BonusPct != agents.BonusPctBandB || g.Observation.Enrolments != 25 {
		t.Fatalf("assessment = %+v", g)
	}
	// bps -> per-mille -> bps round trip: retention floors (4000 -> 400
	// -> 4000), withdrawal ceilings (1001 -> 101 -> 1010); the gate flags
	// re-derive from the restored rate.
	if g.Observation.ContributionRateBps != 4000 {
		t.Fatalf("contribution rate = %d, want 4000", g.Observation.ContributionRateBps)
	}
	if g.Observation.WithdrawalRateBps != 1010 {
		t.Fatalf("withdrawal rate = %d, want 1010", g.Observation.WithdrawalRateBps)
	}
	if !g.BonusGated || g.HardGated {
		t.Fatalf("gate flags = bonus %v hard %v", g.BonusGated, g.HardGated)
	}
	// Filters.
	byPeriod, err := repo.LoadAssessments(ctx, tenant, "", "2026-Q4")
	if err != nil || len(byPeriod) != 1 {
		t.Fatalf("LoadAssessments period = %v, %v", byPeriod, err)
	}
	if none, err := repo.LoadAssessments(ctx, tenant, "agt-2", ""); err != nil || len(none) != 0 {
		t.Fatalf("LoadAssessments agt-2 = %v, %v", none, err)
	}
}

func TestAgentRepoCommissions(t *testing.T) {
	repo, innovate, tenant := openAgentRepo(t)
	ctx := context.Background()

	// agent_commission FK-references agent: accredit first.
	if err := innovate.InsertAgent(ctx, agents.Agent{
		ID: "agt-1", TenantID: tenant, Name: "Agent", Phone: "0801",
		StateCode: "LA", CommissionBps: 250, AccreditedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	// Legacy flat row via the Tranche-17 insert (kind column defaults '').
	flat := agents.Commission{
		ID: "agc-1", TenantID: tenant, AgentID: "agt-1", Kind: agents.KindFlat,
		Contribution: money.NGN(10000), Amount: money.NGN(25),
		Period: "2026-Q4", At: time.Now().UTC(),
	}
	if err := innovate.InsertCommission(ctx, flat); err != nil {
		t.Fatal(err)
	}
	// KPI bonus row via the Wave-10 repo (kind included).
	bonus := agents.Commission{
		ID: "agc-2", TenantID: tenant, AgentID: "agt-1", Kind: agents.KindPerformanceBonus,
		Contribution: money.NGN(50000), Amount: money.NGN(20000),
		Period: "2026-Q4", At: time.Now().UTC(),
	}
	if err := repo.SaveCommission(ctx, bonus); err != nil {
		t.Fatal(err)
	}
	// Idempotent by (tenant, id).
	if err := repo.SaveCommission(ctx, bonus); err != nil {
		t.Fatal(err)
	}

	got, err := repo.ListCommissions(ctx, tenant, "agt-1", "2026-Q4")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("ListCommissions = %d rows, want 2", len(got))
	}
	// The legacy insert reads back with empty kind (= flat per the
	// CommissionKind contract); the Wave-10 row keeps its kind.
	var legacy, sawBonus int
	for _, c := range got {
		switch c.Kind {
		case "":
			legacy++
			if c.Amount != money.NGN(25) {
				t.Fatalf("legacy commission = %+v", c)
			}
		case agents.KindPerformanceBonus:
			sawBonus++
			if c.Amount != money.NGN(20000) || c.Contribution != money.NGN(50000) {
				t.Fatalf("bonus commission = %+v", c)
			}
		default:
			t.Fatalf("unexpected kind: %+v", c)
		}
	}
	if legacy != 1 || sawBonus != 1 {
		t.Fatalf("legacy/bonus = %d/%d: %+v", legacy, sawBonus, got)
	}
}

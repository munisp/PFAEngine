package store

// End-to-end boot rehydration for the Tranche-17 innovation domains:
// write rows through InnovateRepo, then rebuild the in-memory engines
// from the repo readers exactly as cmd/member-svc boot does. Live DB
// gated on TEST_DATABASE_URL with db/migrations applied (0007).

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/embedded"
	"github.com/munisp/pfaengine/internal/escalation"
	"github.com/munisp/pfaengine/internal/fraud"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/mortgage"
	"github.com/munisp/pfaengine/internal/succession"
)

func TestInnovateRehydrateLiveDB(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewInnovateRepo(db)
	tenant := "rehydrate-" + time.Now().Format("20060102150405.000000000")
	now := time.Now().UTC()

	// Seed durable rows via the write-through methods.
	fc := fraud.Case{ID: "fc-900001", TenantID: tenant, MemberID: "m1", Score: 80,
		Signals: []string{"GEO_JUMP"}, Tx: fraud.Tx{TenantID: tenant, MemberID: "m1", Amount: money.NGN(900000), Kind: "WITHDRAWAL"},
		Status: fraud.CaseOpen, OpenedAt: now}
	if err := repo.InsertFraudCase(ctx, fc); err != nil {
		t.Fatal(err)
	}
	key := embedded.Key{ID: "key-900001", TenantID: tenant, Label: "payroll",
		Hash: "deadbeef", Scopes: []embedded.Scope{embedded.ScopeBalanceRead}, CreatedAt: now}
	if err := repo.InsertAPIKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	wh := embedded.Webhook{ID: "wh-900001", TenantID: tenant, URL: "https://x.example/h",
		Events: []string{"contribution.posted"}, Secret: "sekret", Active: true, CreatedAt: now}
	if err := repo.InsertWebhook(ctx, wh); err != nil {
		t.Fatal(err)
	}
	ag := agents.Agent{ID: "agt-900001", TenantID: tenant, Name: "Ada", Phone: "+234801",
		StateCode: "LA", CommissionBps: 200, AccreditedAt: now}
	if err := repo.InsertAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	en := agents.Enrolment{ID: "age-900001", TenantID: tenant, AgentID: ag.ID, RSAID: "rsa-1",
		Name: "Trader", Phone: "+234802", Trade: "trader", At: now}
	if err := repo.InsertAgentEnrolment(ctx, en); err != nil {
		t.Fatal(err)
	}
	cm := agents.Commission{ID: "agc-900001", TenantID: tenant, AgentID: ag.ID,
		Contribution: money.NGN(50000), Amount: money.NGN(1000), Period: "2026-05", At: now}
	if err := repo.InsertCommission(ctx, cm); err != nil {
		t.Fatal(err)
	}
	nom := succession.Nomination{ID: "nom-900001", TenantID: tenant, MemberID: "m1", Version: 1,
		Beneficiaries: []succession.Beneficiary{{Name: "NOK", Relationship: "spouse", ShareBps: 10000}},
		ConfirmedAt:   now, NextReconfirmDue: now.AddDate(1, 0, 0)}
	if err := repo.InsertNomination(ctx, nom); err != nil {
		t.Fatal(err)
	}
	app := mortgage.Application{ID: "mtg-900001", TenantID: tenant, MemberID: "m1",
		RSABalance: money.NGN(4000000), Amount: money.NGN(1000000), LenderRef: "L-1",
		Status: mortgage.AppSubmitted, SubmittedAt: now}
	if err := repo.InsertMortgageApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	ru := escalation.Rule{ID: "esc-900001", TenantID: tenant, MemberID: "m1", BaseRateBps: 1800,
		StepBps: 100, MaxBps: 2500, CurrentBps: 1800, CreatedAt: now}
	if err := repo.UpsertEscalationRule(ctx, ru); err != nil {
		t.Fatal(err)
	}

	// --- Restart simulation: rebuild engines from the durable rows. ----

	fraudE := fraud.NewEngine()
	cases, err := repo.FraudCases(ctx, tenant, false)
	if err != nil || len(cases) != 1 {
		t.Fatalf("FraudCases: %v %d", err, len(cases))
	}
	for _, c := range cases {
		fraudE.LoadCase(c)
	}
	if got := fraudE.Cases(tenant, true); len(got) != 1 || got[0].ID != fc.ID {
		t.Fatalf("fraud queue after rehydrate: %+v", got)
	}

	embE := embedded.NewEngine()
	keys, err := repo.APIKeys(ctx, tenant)
	if err != nil || len(keys) != 1 {
		t.Fatalf("APIKeys: %v %d", err, len(keys))
	}
	for _, k := range keys {
		embE.LoadKey(k)
	}
	hooks, err := repo.Webhooks(ctx, tenant)
	if err != nil || len(hooks) != 1 || hooks[0].Secret != wh.Secret {
		t.Fatalf("Webhooks: %v %+v", err, hooks)
	}
	for _, w := range hooks {
		embE.LoadWebhook(w)
	}
	if got := embE.Webhooks(tenant); len(got) != 1 || got[0].ID != wh.ID {
		t.Fatalf("webhooks after rehydrate: %+v", got)
	}

	agentsE := agents.NewEngine()
	ags, err := repo.Agents(ctx, tenant)
	if err != nil || len(ags) != 1 {
		t.Fatalf("Agents: %v %d", err, len(ags))
	}
	for _, a := range ags {
		agentsE.LoadAgent(a)
	}
	ens, err := repo.AgentEnrolments(ctx, tenant)
	if err != nil || len(ens) != 1 {
		t.Fatalf("AgentEnrolments: %v %d", err, len(ens))
	}
	for _, e := range ens {
		agentsE.LoadEnrolment(e)
	}
	cms, err := repo.AgentCommissions(ctx, tenant)
	if err != nil || len(cms) != 1 {
		t.Fatalf("AgentCommissions: %v %d", err, len(cms))
	}
	for _, c := range cms {
		agentsE.LoadCommission(c)
	}
	if got := agentsE.CommissionTotal(tenant, ag.ID); got != cm.Amount {
		t.Fatalf("commission total after rehydrate: %s", got.Naira())
	}
	if got := agentsE.Leaderboard(tenant); got[ag.ID] != 1 {
		t.Fatalf("leaderboard after rehydrate: %+v", got)
	}

	succE := succession.NewEngine(365 * 24 * time.Hour)
	noms, err := repo.Nominations(ctx, tenant)
	if err != nil || len(noms) != 1 {
		t.Fatalf("Nominations: %v %d", err, len(noms))
	}
	for _, n := range noms {
		succE.Load(n)
	}
	if cur, err := succE.Current(tenant, "m1"); err != nil || cur.ID != nom.ID {
		t.Fatalf("nomination after rehydrate: %+v %v", cur, err)
	}

	mtgE := mortgage.NewEngine()
	apps, err := repo.MortgageApps(ctx, tenant, "")
	if err != nil || len(apps) != 1 {
		t.Fatalf("MortgageApps: %v %d", err, len(apps))
	}
	for _, a := range apps {
		mtgE.Load(a)
	}
	// Restored SUBMITTED application continues its workflow.
	if _, err := mtgE.Approve(tenant, app.ID, now); err != nil {
		t.Fatalf("approve after rehydrate: %v", err)
	}

	escE := escalation.NewEngine()
	rules, err := repo.EscalationRules(ctx, tenant)
	if err != nil || len(rules) != 1 {
		t.Fatalf("EscalationRules: %v %d", err, len(rules))
	}
	for _, r := range rules {
		escE.LoadRule(r)
	}
	if evs := escE.Tick(tenant, now); len(evs) != 1 {
		t.Fatalf("tick after rehydrate: %+v", evs)
	}
}

package agents

// Wave 10 (NFR-10) durability tests: write-through to an attached Repo
// (never fatal on failure), ref idempotency of the routable activity
// entry point, and DB-wins boot restore. Store-backed round trips live
// in internal/store/agent_repo_test.go.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// fakeRepo is an in-memory agents.Repo capturing write-through calls and
// serving Restore reads. err injects a persistence failure.
type fakeRepo struct {
	mu          sync.Mutex
	activities  []Activity
	assessments []KPIAssessment
	commissions []Commission
	err         error
}

func (f *fakeRepo) SaveActivity(_ context.Context, a Activity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, ex := range f.activities {
		if ex.TenantID == a.TenantID && ex.ID == a.ID {
			return nil
		}
		if a.Ref != "" && ex.TenantID == a.TenantID && ex.AgentID == a.AgentID && ex.Ref == a.Ref {
			return nil
		}
	}
	f.activities = append(f.activities, a)
	return nil
}

func (f *fakeRepo) LoadActivities(_ context.Context, tenantID, agentID, _ string) ([]Activity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Activity
	for _, a := range f.activities {
		if a.TenantID == tenantID && (agentID == "" || a.AgentID == agentID) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeRepo) SaveAssessment(_ context.Context, a KPIAssessment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, ex := range f.assessments {
		if ex.TenantID == a.TenantID && ex.AgentID == a.AgentID && ex.Period == a.Period {
			return nil
		}
	}
	f.assessments = append(f.assessments, a)
	return nil
}

func (f *fakeRepo) LoadAssessments(_ context.Context, tenantID, agentID, period string) ([]KPIAssessment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []KPIAssessment
	for _, a := range f.assessments {
		if a.TenantID != tenantID {
			continue
		}
		if agentID != "" && a.AgentID != agentID {
			continue
		}
		if period != "" && a.Period != period {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeRepo) SaveCommission(_ context.Context, c Commission) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, ex := range f.commissions {
		if ex.TenantID == c.TenantID && ex.ID == c.ID {
			return nil
		}
	}
	f.commissions = append(f.commissions, c)
	return nil
}

func (f *fakeRepo) ListCommissions(_ context.Context, tenantID, agentID, period string) ([]Commission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Commission
	for _, c := range f.commissions {
		if c.TenantID != tenantID {
			continue
		}
		if agentID != "" && c.AgentID != agentID {
			continue
		}
		if period != "" && c.Period != period {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeRepo) counts() (acts, asms, comms int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.activities), len(f.assessments), len(f.commissions)
}

func TestRecordActivityWriteThroughAndRefIdempotency(t *testing.T) {
	e := NewEngine()
	fr := &fakeRepo{}
	e.AttachRepo(fr)
	a := e.Accredit("t1", "Agent", "0801", "LA", 250, now)

	// ENROLMENT attribution link: no amount or prior enrolment required.
	en, err := e.RecordActivity("t1", a.ID, "m-1", ActivityEnrolment, 0, "ref-1", now)
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent by ref: a repeat returns the original row.
	again, err := e.RecordActivity("t1", a.ID, "m-1", ActivityEnrolment, 0, "ref-1", now)
	if err != nil || again.ID != en.ID {
		t.Fatalf("idempotent repeat = %+v, %v (want %s)", again, err, en.ID)
	}
	// CONTRIBUTION attaches to the book built by the ENROLMENT link.
	if _, err := e.RecordActivity("t1", a.ID, "m-1", ActivityContribution, money.NGN(5000), "ref-2", now); err != nil {
		t.Fatal(err)
	}
	// A member the agent never mobilised is rejected (book integrity).
	if _, err := e.RecordActivity("t1", a.ID, "m-2", ActivityContribution, money.NGN(1), "", now); !errors.Is(err, ErrNotMobilised) {
		t.Fatalf("unmobilised contribution err = %v", err)
	}
	if _, err := e.RecordActivity("t1", a.ID, "m-2", ActivityContingencyWithdrawal, 0, "", now); !errors.Is(err, ErrNotMobilised) {
		t.Fatalf("unmobilised withdrawal err = %v", err)
	}
	// CONTRIBUTION requires a positive amount.
	if _, err := e.RecordActivity("t1", a.ID, "m-1", ActivityContribution, 0, "", now); !errors.Is(err, ErrBadAmount) {
		t.Fatalf("zero contribution err = %v", err)
	}
	if _, err := e.RecordActivity("t1", a.ID, "m-1", "NOPE", 0, "", now); !errors.Is(err, ErrBadActivityKind) {
		t.Fatalf("bad kind err = %v", err)
	}
	if _, err := e.RecordActivity("t1", "agt-999999", "m-1", ActivityEnrolment, 0, "", now); !errors.Is(err, ErrNoAgent) {
		t.Fatalf("unknown agent err = %v", err)
	}
	// Write-through: the ref-idempotent repeat did not duplicate the row.
	if acts, _, _ := fr.counts(); acts != 2 {
		t.Fatalf("repo activities = %d, want 2", acts)
	}
}

func TestRecordActivityPersistFailureNotFatal(t *testing.T) {
	e := NewEngine()
	repoErr := errors.New("db down")
	e.AttachRepo(&fakeRepo{err: repoErr})
	a := e.Accredit("t1", "Agent", "0801", "LA", 250, now)

	var mu sync.Mutex
	var got []error
	prev := persist.OnError
	persist.OnError = func(err error) { mu.Lock(); got = append(got, err); mu.Unlock() }
	defer func() { persist.OnError = prev }()

	if _, err := e.RecordActivity("t1", a.ID, "m-1", ActivityEnrolment, 0, "", now); err != nil {
		t.Fatalf("write-through failure must not be fatal: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !errors.Is(got[0], repoErr) {
		t.Fatalf("persist.OnError calls = %v", got)
	}
}

func TestAssessWriteThrough(t *testing.T) {
	e := NewEngine()
	fr := &fakeRepo{}
	e.AttachRepo(fr)
	a := setupKPIAgent(t, e, 25)
	contributeN(t, e, a.ID, 10) // 40% contribution rate -> Band B (20% bonus)

	asm, err := e.Assess("t1", a.ID, "2026-Q4", money.NGN(100000), now)
	if err != nil {
		t.Fatal(err)
	}
	if asm.Band != BandB || asm.MultiplierBps != MultiplierBandB || asm.BonusPct != BonusPctBandB {
		t.Fatalf("assessment = band %s mult %d pct %d", asm.Band, asm.MultiplierBps, asm.BonusPct)
	}
	wantBonus := money.Kobo(2000000) // 20% of 100000 NGN in kobo
	if asm.BonusKobo != wantBonus || asm.BonusCommissionID == "" {
		t.Fatalf("bonus = %d (want %d), commission %q", asm.BonusKobo, wantBonus, asm.BonusCommissionID)
	}
	// The assessment and its bonus WORM commission row both persisted.
	asms, comms := 0, 0
	if _, asms, comms = fr.counts(); asms != 1 || comms != 1 {
		t.Fatalf("repo assessments/commissions = %d/%d, want 1/1", asms, comms)
	}
	fr.mu.Lock()
	c := fr.commissions[0]
	fr.mu.Unlock()
	if c.Kind != KindPerformanceBonus || c.Amount != wantBonus || c.Period != "2026-Q4" {
		t.Fatalf("bonus commission = %+v", c)
	}
	// One assessment per (agent, period): a repeat is not persisted twice.
	if _, err := e.Assess("t1", a.ID, "2026-Q4", money.NGN(100000), now); !errors.Is(err, ErrKPIAssessed) {
		t.Fatalf("repeat assess err = %v", err)
	}
	if _, asms, comms = fr.counts(); asms != 1 || comms != 1 {
		t.Fatalf("after repeat: repo assessments/commissions = %d/%d", asms, comms)
	}
}

func TestRestoreDBWins(t *testing.T) {
	// e1 builds the durable state via write-through.
	e1 := NewEngine()
	fr := &fakeRepo{}
	e1.AttachRepo(fr)
	a := setupKPIAgent(t, e1, 25)
	contributeN(t, e1, a.ID, 10)
	if _, err := e1.RecordActivity("t1", a.ID, "m-9", ActivityEnrolment, 0, "ref-9", now); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.Assess("t1", a.ID, "2026-Q4", money.NGN(100000), now); err != nil {
		t.Fatal(err)
	}

	// e2 simulates a fresh boot: stale volatile rows for the tenant are
	// replaced by the durable ones (DB wins).
	e2 := NewEngine()
	e2.AttachRepo(fr)
	e2.LoadAgent(a)
	e2.LoadActivity(Activity{ID: "aga-999999", TenantID: "t1", AgentID: a.ID,
		RSAID: "m-stale", Kind: ActivityEnrolment, At: now})
	if err := e2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	// The stale row is gone; the durable activity/assessment/commission
	// are back.
	for _, act := range e2.activities {
		if act.RSAID == "m-stale" {
			t.Fatalf("stale activity survived restore: %+v", act)
		}
	}
	if _, ok := e2.Assessment("t1", a.ID, "2026-Q4"); !ok {
		t.Fatal("restored assessment missing")
	}
	if got := e2.BonusTotal("t1", a.ID); got != money.Kobo(2000000) {
		t.Fatalf("restored bonus total = %d, want 2000000", got)
	}
	// Post-restore the in-memory engine is authoritative: a repeat
	// assessment is rejected from restored state.
	if _, err := e2.Assess("t1", a.ID, "2026-Q4", money.NGN(1), now); !errors.Is(err, ErrKPIAssessed) {
		t.Fatalf("assess after restore err = %v", err)
	}
}

func TestRestoreNilRepoNoOp(t *testing.T) {
	e := NewEngine()
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	e.AttachRepo(nil) // in-memory mode: no panic
	a := e.Accredit("t1", "Agent", "0801", "LA", 250, now)
	if _, err := e.RecordActivity("t1", a.ID, "m-1", ActivityEnrolment, 0, "", now); err != nil {
		t.Fatal(err)
	}
}

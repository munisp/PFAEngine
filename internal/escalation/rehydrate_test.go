package escalation

import (
	"testing"
	"time"
)

func TestLoadRuleIdempotent(t *testing.T) {
	e := NewEngine()
	now := time.Now().UTC()
	ru := Rule{ID: "esc-000012", TenantID: "t1", MemberID: "m1", BaseRateBps: 1800,
		StepBps: 100, MaxBps: 2500, CurrentBps: 1900, CreatedAt: now}
	e.LoadRule(ru)
	e.LoadRule(ru)
	if got, ok := e.Rule("t1", "m1"); !ok || got.CurrentBps != 1900 {
		t.Fatalf("rule after rehydrate: %+v ok=%v", got, ok)
	}
	// Tick steps the restored rule (state survives the restart).
	evs := e.Tick("t1", now)
	if len(evs) != 1 || evs[0].ToBps != 2000 {
		t.Fatalf("tick after rehydrate: %+v", evs)
	}
	// Sequence advanced past restored IDs.
	ru2, err := e.Enrol("t1", "m2", 1800, 100, 2500, now)
	if err != nil {
		t.Fatal(err)
	}
	if ru2.ID == "esc-000012" {
		t.Fatalf("ID collision after rehydrate: %s", ru2.ID)
	}
}

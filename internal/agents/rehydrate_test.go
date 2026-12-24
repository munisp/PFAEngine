package agents

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestLoadIdempotent(t *testing.T) {
	e := NewEngine()
	now := time.Now().UTC()
	a := Agent{ID: "agt-000021", TenantID: "t1", Name: "Ada", Phone: "+234801",
		StateCode: "LA", CommissionBps: 200, AccreditedAt: now}
	en := Enrolment{ID: "age-000022", TenantID: "t1", AgentID: "agt-000021",
		RSAID: "rsa-1", Name: "Trader", Phone: "+234802", Trade: "trader", At: now}
	cm := Commission{ID: "agc-000023", TenantID: "t1", AgentID: "agt-000021",
		Contribution: money.NGN(50000), Amount: money.NGN(1000), Period: "2026-05", At: now}
	for i := 0; i < 2; i++ { // loading twice is idempotent
		e.LoadAgent(a)
		e.LoadEnrolment(en)
		e.LoadCommission(cm)
	}
	// Restored agent can keep working (suspension/enrolment state intact).
	if _, err := e.Enrol("t1", "agt-000021", "rsa-2", "Farmer", "+234803", "farmer", now); err != nil {
		t.Fatalf("enrol after rehydrate: %v", err)
	}
	if got := e.Leaderboard("t1"); got["agt-000021"] != 2 {
		t.Fatalf("leaderboard after rehydrate: %+v", got)
	}
	if got := e.CommissionTotal("t1", "agt-000021"); got != money.NGN(1000) {
		t.Fatalf("commission total after rehydrate: %s", got.Naira())
	}
	// Sequence advanced past restored IDs (agents/enrolments/commissions share it).
	a2 := e.Accredit("t1", "Bala", "+234804", "KN", 150, now)
	if a2.ID == "agt-000021" || a2.ID == "age-000022" || a2.ID == "agc-000023" {
		t.Fatalf("ID collision after rehydrate: %s", a2.ID)
	}
}

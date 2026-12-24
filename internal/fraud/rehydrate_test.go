package fraud

import (
	"testing"
	"time"
)

func TestLoadCaseIdempotent(t *testing.T) {
	e := NewEngine()
	now := time.Now().UTC()
	c := Case{ID: "fc-000041", TenantID: "t1", MemberID: "m1", Score: 75,
		Signals: []string{"VELOCITY_SPIKE"}, Tx: Tx{TenantID: "t1", MemberID: "m1"},
		Status: CaseOpen, OpenedAt: now}
	e.LoadCase(c)
	// Durable resolve wins on reload.
	c.Status = CaseCleared
	e.LoadCase(c)
	e.LoadCase(c) // duplicate is a no-op
	cases := e.Cases("t1", false)
	if len(cases) != 1 || cases[0].Status != CaseCleared {
		t.Fatalf("rehydrated cases: %+v", cases)
	}
	if got := len(e.Cases("t1", true)); got != 0 {
		t.Fatalf("cleared case must leave the open queue, got %d", got)
	}
	// Sequence advanced: a new auto-opened case gets fc-000042+.
	score, _, opened := e.Score(Tx{TenantID: "t1", MemberID: "m9", Amount: 60000000,
		Channel: "WEB", At: now.AddDate(0, 0, 400)})
	_ = score
	if opened != nil && opened.ID <= "fc-000041" {
		t.Fatalf("new case ID %s collides with restored", opened.ID)
	}
}

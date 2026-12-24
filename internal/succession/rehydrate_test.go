package succession

import (
	"testing"
	"time"
)

func TestLoadIdempotent(t *testing.T) {
	e := NewEngine(365 * 24 * time.Hour)
	now := time.Now().UTC()
	bens := []Beneficiary{{Name: "NOK", Relationship: "spouse", ShareBps: 10000}}
	v1 := Nomination{ID: "nom-000003", TenantID: "t1", MemberID: "m1", Version: 1,
		Beneficiaries: bens, ConfirmedAt: now.AddDate(-1, 0, 0),
		NextReconfirmDue: now, Superseded: true}
	v2 := Nomination{ID: "nom-000009", TenantID: "t1", MemberID: "m1", Version: 2,
		Beneficiaries: bens, ConfirmedAt: now, NextReconfirmDue: now.AddDate(1, 0, 0)}
	e.Load(v1)
	e.Load(v2)
	e.Load(v1) // duplicate skipped
	if got := e.History("t1", "m1"); len(got) != 2 {
		t.Fatalf("history after rehydrate: %+v", got)
	}
	cur, err := e.Current("t1", "m1")
	if err != nil || cur.Version != 2 {
		t.Fatalf("current after rehydrate: %+v %v", cur, err)
	}
	// New nomination continues the version chain and the ID sequence.
	n, err := e.Nominate("t1", "m1", bens, now)
	if err != nil {
		t.Fatal(err)
	}
	if n.Version != 3 || n.ID == "nom-000009" {
		t.Fatalf("post-rehydrate nomination: %+v", n)
	}
}

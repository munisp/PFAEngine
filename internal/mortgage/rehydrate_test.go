package mortgage

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestLoadIdempotent(t *testing.T) {
	e := NewEngine()
	now := time.Now().UTC()
	a := Application{ID: "mtg-000007", TenantID: "t1", MemberID: "m1",
		RSABalance: money.NGN(4000000), Amount: money.NGN(1000000), LenderRef: "L-1",
		Status: AppApproved, SubmittedAt: now}
	e.Load(a)
	e.Load(a)
	if got := e.List("t1", ""); len(got) != 1 || got[0].Status != AppApproved {
		t.Fatalf("rehydrated apps: %+v", got)
	}
	// Restored APPROVED application can still disburse (workflow survives).
	if _, err := e.Disburse("t1", "mtg-000007", now); err != nil {
		t.Fatalf("disburse after rehydrate: %v", err)
	}
	// Sequence advanced past restored IDs.
	a2, err := e.Apply("t1", "m2", money.NGN(4000000), money.NGN(500000), "L-2", true, now)
	if err != nil {
		t.Fatal(err)
	}
	if a2.ID == "mtg-000007" {
		t.Fatalf("ID collision after rehydrate: %s", a2.ID)
	}
}

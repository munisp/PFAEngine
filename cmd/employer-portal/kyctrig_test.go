package main

// Wave 30 (Track B): employer.registered → KYB business review trigger.

import (
	"testing"

	"github.com/munisp/pfaengine/internal/kyctrig"
)

func TestEmployerRegisteredOpensKYBReview(t *testing.T) {
	wireKYCTrig() // DATABASE_URL unset in unit runs ⇒ in-memory stack
	e := Employer{ID: "emp-test-1", TenantID: "t1", Name: "Acme Test Ltd", RCNumber: "RC123456"}
	triggerEmployerRegistered("t1", e)

	trigMu.Lock()
	eng := trig
	trigMu.Unlock()
	if eng == nil {
		t.Fatal("kyctrig engine not wired")
	}
	trigs := eng.List("t1", "", "emp-test-1")
	if len(trigs) != 1 {
		t.Fatalf("triggers = %+v", trigs)
	}
	tr := trigs[0]
	if tr.Event != kyctrig.EventEmployerRegistered || tr.Action != kyctrig.ActionOpenKYBReview {
		t.Fatalf("trigger = %+v", tr)
	}
	if tr.BusinessID == "" || tr.CaseID == "" {
		t.Fatalf("KYB review/case not opened: %+v", tr)
	}
	// Replay (retried registration submit): same dedup key ⇒ same record.
	triggerEmployerRegistered("t1", e)
	if n := len(eng.List("t1", "", "emp-test-1")); n != 1 {
		t.Fatalf("replay double-opened: %d", n)
	}
}

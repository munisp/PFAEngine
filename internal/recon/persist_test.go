package recon

import (
	"testing"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist/persisttest"
)

func TestExceptionsSurviveRestart(t *testing.T) {
	store := persisttest.New()
	e := NewEngine()
	e.AttachSink(store)
	s := cleanSchedule()
	receipts := []Receipt{ // PEN100 short-paid, PEN200 paid in full
		{ID: "r1", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN100", Amount: money.NGN(100000), ValueDate: "2026-11-05", Source: "PCRS"},
		{ID: "r2", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN200", Amount: money.NGN(90000), ValueDate: "2026-11-05", Source: "PCRS"},
	}
	if res := e.Reconcile(s, receipts); res.ExceptionCnt != 1 {
		t.Fatalf("want 1 exception, got %+v", res)
	}
	if store.Count(snapshotKind) != 1 {
		t.Fatalf("exception not persisted")
	}

	fresh := NewEngine()
	if err := fresh.Restore(store.LoadAll()); err != nil {
		t.Fatal(err)
	}
	open := fresh.Exceptions("t1")
	if len(open) != 1 || open[0].RSAPIN != "PEN100" {
		t.Fatalf("restored exceptions = %+v", open)
	}
	// The sequence continues past restored IDs, so new exceptions never collide.
	fresh.AttachSink(store)
	s2 := cleanSchedule()
	s2.ID = "s2"
	fresh.Reconcile(s2, receipts)
	if store.Count(snapshotKind) != 2 {
		t.Fatalf("second exception should be a new id, store has %d", store.Count(snapshotKind))
	}
}

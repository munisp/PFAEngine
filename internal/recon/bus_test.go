package recon

import (
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
)

type fakeBus struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (f *fakeBus) Publish(e events.Envelope) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.envs = append(f.envs, e)
}

func TestReconPublishesRaisedAndResolved(t *testing.T) {
	e := NewEngine()
	bus := &fakeBus{}
	e.SetBus(bus)

	sched := &contribution.Schedule{
		ID: "s1", TenantID: "t1", EmployerID: "emp1", Period: "2026-11",
		Lines: []contribution.Line{contribution.SplitLine("PEN100", money.NGN(800000), 0, false)},
	}
	// No receipts: the scheduled line raises UNMATCHED_RECEIPT.
	res := e.Reconcile(sched, nil)
	if res.ExceptionCnt != 1 || len(res.ExceptionIDs) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if len(bus.envs) != 1 || bus.envs[0].Topic != events.TopicReconException {
		t.Fatalf("raised events = %+v", bus.envs)
	}
	if bus.envs[0].AggregateID != res.ExceptionIDs[0] || bus.envs[0].TenantID != "t1" {
		t.Fatalf("envelope = %+v", bus.envs[0])
	}

	if err := e.Resolve(res.ExceptionIDs[0], "AUTO_MATCH", "ops-1"); err != nil {
		t.Fatal(err)
	}
	if len(bus.envs) != 2 || bus.envs[1].Topic != events.TopicReconResolved {
		t.Fatalf("resolved events = %+v", bus.envs)
	}
}

func TestNilBusReconStillWorks(t *testing.T) {
	e := NewEngine() // no bus
	sched := &contribution.Schedule{
		ID: "s1", TenantID: "t1", EmployerID: "emp1", Period: "2026-11",
		Lines: []contribution.Line{contribution.SplitLine("PEN100", money.NGN(800000), 0, false)},
	}
	res := e.Reconcile(sched, nil)
	if err := e.Resolve(res.ExceptionIDs[0], "REFUND", "ops-1"); err != nil {
		t.Fatal(err)
	}
}

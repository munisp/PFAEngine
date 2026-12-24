package docupload

import (
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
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

func TestReviewApprovePublishesKYCVerified(t *testing.T) {
	e := New(nil) // no casemgmt
	bus := &fakeBus{}
	e.SetBus(bus)

	d, err := e.Submit("t1", "m1", DocNINSlip, "nin.pdf", "application/pdf", 1024, "oss://b/nin.pdf", "sha")
	if err != nil {
		t.Fatal(err)
	}
	// Submit is silent (no canonical topic).
	if len(bus.envs) != 0 {
		t.Fatalf("submit published %d events, want 0", len(bus.envs))
	}
	if _, err := e.Review("t1", d.ID, "compliance-1", true, "ok"); err != nil {
		t.Fatal(err)
	}
	if len(bus.envs) != 1 {
		t.Fatalf("events = %d, want 1", len(bus.envs))
	}
	env := bus.envs[0]
	if env.Topic != events.TopicKYCVerified || env.TenantID != "t1" || env.AggregateID != d.ID {
		t.Fatalf("envelope = %+v", env)
	}
}

func TestReviewRejectSilentAndNilBus(t *testing.T) {
	e := New(nil)
	bus := &fakeBus{}
	e.SetBus(bus)
	d, err := e.Submit("t1", "m1", DocIDCard, "id.pdf", "application/pdf", 1024, "oss://b/id.pdf", "sha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Review("t1", d.ID, "compliance-1", false, "blurry"); err != nil {
		t.Fatal(err)
	}
	if len(bus.envs) != 0 {
		t.Fatalf("rejection published %d events, want 0", len(bus.envs))
	}

	// Nil bus must not panic.
	e2 := New(nil)
	d2, err := e2.Submit("t1", "m1", DocIDCard, "id.pdf", "application/pdf", 1024, "oss://b/id2.pdf", "sha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e2.Review("t1", d2.ID, "compliance-1", true, "ok"); err != nil {
		t.Fatal(err)
	}
}

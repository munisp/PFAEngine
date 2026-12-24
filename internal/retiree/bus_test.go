package retiree

import (
	"sync"
	"testing"
	"time"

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

func (f *fakeBus) topics() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.envs))
	for _, e := range f.envs {
		out = append(out, e.Topic)
	}
	return out
}

func hasTopic(ts []string, want string) bool {
	for _, t := range ts {
		if t == want {
			return true
		}
	}
	return false
}

func TestCampaignPublishesSuspensionAndDue(t *testing.T) {
	r := NewRegister()
	bus := &fakeBus{}
	r.SetBus(bus)

	enrolled := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	r.Enroll("t1", "rsa-1", money.NGN(50000), "bank-1", enrolled)

	// Inside the grace window (12mo + <3mo): liveness due.
	dueSoon, suspended := r.Campaign("t1", enrolled.AddDate(1, 1, 15))
	if len(dueSoon) != 1 || len(suspended) != 0 {
		t.Fatalf("campaign = %v, %v", dueSoon, suspended)
	}
	if ts := bus.topics(); len(ts) != 1 || !hasTopic(ts, events.TopicLivenessDue) {
		t.Fatalf("topics = %v, want [%s]", ts, events.TopicLivenessDue)
	}

	// Repeat campaign inside grace: no duplicate liveness.due event.
	r.Campaign("t1", enrolled.AddDate(1, 1, 20))
	if ts := bus.topics(); len(ts) != 1 {
		t.Fatalf("duplicate liveness.due emitted: %v", ts)
	}

	// Past the 3-month grace: suspension event, once.
	_, suspended = r.Campaign("t1", enrolled.AddDate(1, 4, 1))
	if len(suspended) != 1 {
		t.Fatalf("suspended = %v", suspended)
	}
	if ts := bus.topics(); len(ts) != 2 || !hasTopic(ts, events.TopicRetireeSuspended) {
		t.Fatalf("topics = %v, want liveness.due + suspended", ts)
	}

	// Liveness completion event.
	if !r.RecordLiveness("rsa-1", enrolled.AddDate(1, 4, 2)) {
		t.Fatal("record liveness")
	}
	if ts := bus.topics(); len(ts) != 3 || !hasTopic(ts, events.TopicLivenessCompleted) {
		t.Fatalf("topics = %v, want + %s", ts, events.TopicLivenessCompleted)
	}
}

func TestNilBusRetireeStillWorks(t *testing.T) {
	r := NewRegister() // no bus
	r.Enroll("t1", "rsa-1", money.NGN(50000), "bank-1", time.Now())
	if !r.RecordLiveness("rsa-1", time.Now()) {
		t.Fatal("record liveness")
	}
	r.SetBus(nil)
	r.Campaign("t1", time.Now().AddDate(2, 0, 0))
}

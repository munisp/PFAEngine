package benefit

import (
	"sync"
	"testing"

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

func TestSubmitAndDecidePublishClaimTopics(t *testing.T) {
	s := NewService()
	bus := &fakeBus{}
	s.SetBus(bus)

	c, err := s.Submit("t1", "rsa-1", LumpSum, money.NGN(500000), money.NGN(2000000), 52, 0, "v1", "member-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(c.ID, "approver-1", true, "docs ok"); err != nil {
		t.Fatal(err)
	}
	ts := bus.topics()
	if len(ts) != 2 || ts[0] != events.TopicClaimSubmitted || ts[1] != events.TopicClaimDecided {
		t.Fatalf("topics = %v, want [%s %s]", ts, events.TopicClaimSubmitted, events.TopicClaimDecided)
	}
	for _, env := range bus.envs {
		if env.TenantID != "t1" || env.AggregateID != c.ID {
			t.Fatalf("envelope = %+v", env)
		}
	}
}

func TestNilBusBenefitStillWorks(t *testing.T) {
	s := NewService() // no bus
	c, err := s.Submit("t1", "rsa-1", LumpSum, money.NGN(500000), money.NGN(2000000), 52, 0, "v1", "member-1")
	if err != nil {
		t.Fatal(err)
	}
	s.SetBus(nil)
	if _, err := s.Decide(c.ID, "approver-1", true, "ok"); err != nil {
		t.Fatal(err)
	}
}

package onboarding

import (
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/audit"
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

func TestMemberPipelinePublishesBackboneTopics(t *testing.T) {
	s := NewStore(audit.NewStore())
	bus := &fakeBus{}
	s.SetBus(bus)

	c, err := s.Create("t1", StakeholderMember, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"nin_verify", "bvn_validate", "consent_record", "liveness_enroll", "rsa_open"} {
		if err := s.Advance(c.ID, step); err != nil {
			t.Fatalf("advance %s: %v", step, err)
		}
	}
	got, _ := s.Get(c.ID)
	if got.Status != StatusActive {
		t.Fatalf("status = %s, want ACTIVE", got.Status)
	}
	ts := bus.topics()
	for _, want := range []string{events.TopicConsentRecorded, events.TopicRSAOpened, events.TopicMemberCreated} {
		if !hasTopic(ts, want) {
			t.Fatalf("topics %v missing %s", ts, want)
		}
	}
}

func TestNilBusOnboardingStillWorks(t *testing.T) {
	s := NewStore(audit.NewStore()) // no bus: must not panic
	c, err := s.Create("t1", StakeholderMember, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(c.ID, "nin_verify"); err != nil {
		t.Fatal(err)
	}
	s.SetBus(nil)
	if err := s.Advance(c.ID, "bvn_validate"); err != nil {
		t.Fatal(err)
	}
}

package ekyc

import (
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/docupload"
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

// drive walks a session from Start to BIOMETRIC with the given intel.
func drive(t *testing.T, e *Engine, intel DocIntel) Session {
	t.Helper()
	s := e.Start("t1", "m1", "tester")
	var err error
	if s, err = e.SubmitDocument("t1", s.ID, docupload.DocNINSlip, "ref://1", "aW1hZ2U=", false, "tester"); err != nil {
		t.Fatal(err)
	}
	if s, err = e.VerifyIdentity("t1", s.ID, "", "", "", "", "", "tester"); err != nil {
		t.Fatal(err)
	}
	if s, err = e.SubmitBiometric("t1", s.ID, []string{"ZnJhbWU="}, "tester"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDecideAutoApprovePublishesKYCVerified(t *testing.T) {
	e, _ := newEngine(goodIntel)
	bus := &fakeBus{}
	e.SetBus(bus)

	s := drive(t, e, goodIntel)
	if _, err := e.Decide("t1", s.ID, "tester"); err != nil {
		t.Fatal(err)
	}
	got, err := e.Get("t1", s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Decision != DecisionAutoApprove {
		t.Fatalf("decision = %s (risk %d flags %v), want AUTO_APPROVE", got.Decision, got.RiskScore, got.RiskFlags)
	}
	ts := bus.topics()
	if len(ts) != 1 || !hasTopic(ts, events.TopicKYCVerified) {
		t.Fatalf("topics = %v, want [%s]", ts, events.TopicKYCVerified)
	}
	if bus.envs[0].AggregateID != s.ID || bus.envs[0].TenantID != "t1" {
		t.Fatalf("envelope = %+v", bus.envs[0])
	}
}

func TestDecideManualReviewPublishesKYCReview(t *testing.T) {
	e, _ := newEngine(stubIntel{enabled: false}) // fail-closed: manual review
	bus := &fakeBus{}
	e.SetBus(bus)

	s := drive(t, e, stubIntel{enabled: false})
	if _, err := e.Decide("t1", s.ID, "tester"); err != nil {
		t.Fatal(err)
	}
	got, _ := e.Get("t1", s.ID)
	if got.Decision != DecisionManualReview {
		t.Fatalf("decision = %s, want MANUAL_REVIEW", got.Decision)
	}
	ts := bus.topics()
	if len(ts) != 1 || !hasTopic(ts, events.TopicKYCReview) {
		t.Fatalf("topics = %v, want [%s]", ts, events.TopicKYCReview)
	}
}

func TestNilBusDecideStillWorks(t *testing.T) {
	e, _ := newEngine(goodIntel) // no SetBus
	s := drive(t, e, goodIntel)
	if _, err := e.Decide("t1", s.ID, "tester"); err != nil {
		t.Fatal(err)
	}
}

// TestOverrideApprovePublishesKYCVerified: a staff approval of a
// manual-review session emits the same kyc.verified topic as an
// auto-approve, so the onboarding auto-advance treats both verification
// paths uniformly. Rejection stays silent.
func TestOverrideApprovePublishesKYCVerified(t *testing.T) {
	e, _ := newEngine(stubIntel{enabled: false}) // fail-closed: manual review
	bus := &fakeBus{}
	e.SetBus(bus)

	s := drive(t, e, stubIntel{enabled: false})
	if _, err := e.Decide("t1", s.ID, "tester"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Override("t1", s.ID, true, "ops-1", "docs confirmed"); err != nil {
		t.Fatal(err)
	}
	got, _ := e.Get("t1", s.ID)
	if got.Decision != DecisionAutoApprove {
		t.Fatalf("decision = %s, want AUTO_APPROVE after override", got.Decision)
	}
	ts := bus.topics()
	if len(ts) != 2 || ts[1] != events.TopicKYCVerified {
		t.Fatalf("topics = %v, want [kyc.review kyc.verified]", ts)
	}
	if bus.envs[1].AggregateID != s.ID || bus.envs[1].TenantID != "t1" {
		t.Fatalf("envelope = %+v", bus.envs[1])
	}
}

func TestOverrideRejectStaysSilent(t *testing.T) {
	e, _ := newEngine(stubIntel{enabled: false})
	bus := &fakeBus{}
	e.SetBus(bus)

	s := drive(t, e, stubIntel{enabled: false})
	if _, err := e.Decide("t1", s.ID, "tester"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Override("t1", s.ID, false, "ops-1", "bad doc"); err != nil {
		t.Fatal(err)
	}
	ts := bus.topics()
	if len(ts) != 1 || !hasTopic(ts, events.TopicKYCReview) {
		t.Fatalf("topics = %v, want [%s] only", ts, events.TopicKYCReview)
	}
}

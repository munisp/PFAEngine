package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

// fakeSub records one Consumer subscription.
type fakeSub struct {
	topic, group string
	handle       func(events.Envelope)
}

// fakeConsumer is the broker-free stand-in for stream.KafkaConsumer: it
// records subscriptions and delivers envelopes synchronously, so the Kafka
// bridge path is unit-testable without a broker.
type fakeConsumer struct{ subs []fakeSub }

func (f *fakeConsumer) Subscribe(_ context.Context, topic, group string, handle func(events.Envelope)) {
	f.subs = append(f.subs, fakeSub{topic: topic, group: group, handle: handle})
}

// deliver invokes every subscription for topic (at-least-once delivery).
func (f *fakeConsumer) deliver(topic string, e events.Envelope) {
	for _, s := range f.subs {
		if s.topic == topic {
			s.handle(e)
		}
	}
}

// TestKafkaBridgeWiring proves the Wave-5 consumer wiring: with a
// broker-backed consumer the bridge subscribes under the per-service
// group "member-svc" to the shared bridge topics — the onboarding topics
// plus, since Wave 30, the kyctrig bridge topics (kyc.verified feeds BOTH
// bridges, so it is subscribed twice: onboarding handler + trigger-queue
// drain).
func TestKafkaBridgeWiring(t *testing.T) {
	d := newTestDeps()
	fc := &fakeConsumer{}
	d.subscribeKafkaEvents(context.Background(), fc)
	want := len(onboardingBridgeTopics) + len(kyctrigBridgeTopics)
	if len(fc.subs) != want {
		t.Fatalf("subscriptions = %d, want %d (one per bridge handler)", len(fc.subs), want)
	}
	topics := bridgeTopics()
	for _, s := range fc.subs {
		if s.group != "member-svc" {
			t.Fatalf("subscription group = %s, want member-svc", s.group)
		}
		found := false
		for _, topic := range topics {
			if s.topic == topic {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("subscription to non-bridge topic %s", s.topic)
		}
	}
	// kyc.verified must carry both the onboarding and the kyctrig handler.
	kv := 0
	for _, s := range fc.subs {
		if s.topic == events.TopicKYCVerified {
			kv++
		}
	}
	if kv != 2 {
		t.Fatalf("kyc.verified subscriptions = %d, want 2 (onboarding + kyctrig)", kv)
	}
}

// TestKafkaBridgeAdvancesOnboarding proves the shared handler drives the
// Kafka path exactly like the in-process path (see
// TestKYCVerifiedAdvancesOnboarding): a kyc.verified envelope consumed from
// the broker backfills the open MEMBER case's identity-evidence steps,
// consent stays manual, and redelivery is an idempotent no-op
// (at-least-once safe: AdvanceKYCVerified leaves already-backfilled steps
// untouched and maybeActivate links the entity ref exactly once).
func TestKafkaBridgeAdvancesOnboarding(t *testing.T) {
	d := newTestDeps()
	fc := &fakeConsumer{}
	d.subscribeKafkaEvents(context.Background(), fc)
	h := d.handler()

	// Open the MEMBER onboarding case.
	rr := do(t, h, http.MethodPost, "/api/v1/onboarding", "t1",
		`{"stakeholder":"MEMBER","full_name":"Kafka Bridge","dob":"1991-02-03","phone":"+2348000000077","email":"kafka@example.com","nin":"22345678901","bvn":"20987654321"}`)
	if rr.Code != 201 {
		t.Fatalf("create case = %d: %s", rr.Code, rr.Body.String())
	}
	var c struct {
		ID string `json:"id"`
	}
	mustJSON(t, rr, &c)

	// The same envelope the in-process bus would carry, delivered twice
	// (at-least-once redelivery).
	env := events.New(events.TopicKYCVerified, "t1", c.ID, "ekyc", map[string]string{"member_id": c.ID})
	fc.deliver(events.TopicKYCVerified, env)
	fc.deliver(events.TopicKYCVerified, env)

	rr = do(t, h, http.MethodGet, "/api/v1/onboarding/"+c.ID, "t1", "")
	if rr.Code != 200 {
		t.Fatalf("get case = %d", rr.Code)
	}
	var got struct {
		Status string `json:"status"`
		Steps  []struct {
			Name string `json:"name"`
			Done bool   `json:"done"`
		} `json:"steps"`
	}
	mustJSON(t, rr, &got)
	done := map[string]bool{}
	for _, st := range got.Steps {
		done[st.Name] = st.Done
	}
	for _, step := range []string{"nin_verify", "bvn_validate", "liveness_enroll"} {
		if !done[step] {
			t.Fatalf("step %s not backfilled via Kafka bridge: %+v", step, got.Steps)
		}
	}
	if done["consent_record"] || done["rsa_open"] {
		t.Fatalf("consent/rsa_open must stay manual: %+v", got.Steps)
	}
	if got.Status != "KYC_PENDING" {
		t.Fatalf("status = %s, want KYC_PENDING", got.Status)
	}

	// The remaining manual steps complete to activation, exactly once.
	rr = do(t, h, http.MethodPost, "/api/v1/onboarding/"+c.ID+"/steps/consent_record", "t1", `{"consent":true}`)
	if rr.Code != 200 {
		t.Fatalf("consent = %d: %s", rr.Code, rr.Body.String())
	}
	rr = do(t, h, http.MethodPost, "/api/v1/onboarding/"+c.ID+"/steps/rsa_open", "t1", `{}`)
	if rr.Code != 200 {
		t.Fatalf("rsa_open = %d: %s", rr.Code, rr.Body.String())
	}
	var fin struct {
		Status string `json:"status"`
		RefID  string `json:"ref_id"`
	}
	mustJSON(t, rr, &fin)
	if fin.Status != "ACTIVE" || fin.RefID == "" {
		t.Fatalf("final case: %+v, want ACTIVE with ref_id", fin)
	}
	// Late duplicate after the case closed: no error, no state change.
	fc.deliver(events.TopicKYCVerified, env)
}

// TestBridgePathsShareHandler proves the in-process and Kafka paths run
// the same handler logic: with both wired, a delivery over either path
// backfills the case and the other path's redelivery is a no-op — one
// shared handler, no drift.
func TestBridgePathsShareHandler(t *testing.T) {
	d := newTestDeps()
	bus := events.NewBus()
	d.subscribeEvents(bus) // in-process path
	fc := &fakeConsumer{}
	d.subscribeKafkaEvents(context.Background(), fc) // Kafka path
	h := d.handler()

	open := func() string {
		rr := do(t, h, http.MethodPost, "/api/v1/onboarding", "t1",
			`{"stakeholder":"MEMBER","full_name":"Dual Path","dob":"1992-03-04","phone":"+2348000000088","email":"dual@example.com","nin":"32345678901","bvn":"30987654321"}`)
		if rr.Code != 201 {
			t.Fatalf("create case = %d: %s", rr.Code, rr.Body.String())
		}
		var c struct {
			ID string `json:"id"`
		}
		mustJSON(t, rr, &c)
		return c.ID
	}
	backfilled := func(id string) bool {
		rr := do(t, h, http.MethodGet, "/api/v1/onboarding/"+id, "t1", "")
		var got struct {
			Steps []struct {
				Name string `json:"name"`
				Done bool   `json:"done"`
			} `json:"steps"`
		}
		mustJSON(t, rr, &got)
		for _, st := range got.Steps {
			if st.Name == "nin_verify" {
				return st.Done
			}
		}
		return false
	}

	// Case A advanced over the in-process bus; the Kafka redelivery of the
	// same event must be a harmless no-op.
	caseA := open()
	envA := events.New(events.TopicKYCVerified, "t1", caseA, "ekyc", map[string]string{"member_id": caseA})
	bus.Publish(envA)
	if !backfilled(caseA) {
		t.Fatal("case A not backfilled via in-process bus")
	}
	fc.deliver(events.TopicKYCVerified, envA) // duplicate across paths

	// Case B advanced over the Kafka consumer path with the same handler.
	caseB := open()
	envB := events.New(events.TopicKYCVerified, "t1", caseB, "ekyc", map[string]string{"member_id": caseB})
	fc.deliver(events.TopicKYCVerified, envB)
	if !backfilled(caseB) {
		t.Fatal("case B not backfilled via Kafka consumer path")
	}
}

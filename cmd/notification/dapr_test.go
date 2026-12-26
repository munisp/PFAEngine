package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/dapr"
	"github.com/munisp/pfaengine/internal/events"
)

// GET /dapr/subscribe must advertise every notification-relevant topic
// on the platform pubsub, and must not require a tenant header.
func TestDaprSubscribe(t *testing.T) {
	d, _ := newTestDeps(t)
	// Templates must be registered for the send path below.
	registerTemplates(d.svc)
	req := httptest.NewRequest(http.MethodGet, "/dapr/subscribe", nil)
	rec := httptest.NewRecorder()
	d.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe status = %d (%s)", rec.Code, rec.Body.String())
	}
	var subs []daprSubscription
	if err := json.Unmarshal(rec.Body.Bytes(), &subs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(subs) != len(daprSubscriptions) {
		t.Fatalf("subs = %d, want %d", len(subs), len(daprSubscriptions))
	}
	byTopic := map[string]string{}
	for _, s := range subs {
		if s.PubsubName != dapr.DefaultPubsub {
			t.Fatalf("pubsub = %q, want %q", s.PubsubName, dapr.DefaultPubsub)
		}
		byTopic[s.Topic] = s.Route
	}
	for _, want := range []string{events.TopicClaimDecided, events.TopicLivenessDue, events.TopicContributionPosted} {
		r, ok := byTopic[want]
		if !ok {
			t.Fatalf("topic %s missing from %v", want, subs)
		}
		if !strings.HasPrefix(r, "/dapr/events/") {
			t.Fatalf("route %q malformed", r)
		}
	}
}

func cloudEventBody(t *testing.T, env events.Envelope) string {
	t.Helper()
	rawEnv, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	ce := dapr.CloudEvent{
		SpecVersion:     "1.0",
		Type:            env.Topic,
		Source:          "test",
		ID:              env.ID,
		DataContentType: "application/json",
		Data:            rawEnv,
	}
	b, err := json.Marshal(ce)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A claim.decided delivery sends the member-notification template
// through the SAME templated-send pipeline as the direct send API.
func TestDaprTopicDeliverySends(t *testing.T) {
	d, _ := newTestDeps(t)
	registerTemplates(d.svc)

	env := events.New(events.TopicClaimDecided, "t1", "clm-1", "benefit",
		map[string]any{"claim_id": "clm-1", "rsa_id": "RSA-1", "state": "APPROVED"})
	req := httptest.NewRequest(http.MethodPost, "/dapr/events/"+events.TopicClaimDecided,
		strings.NewReader(cloudEventBody(t, env)))
	rec := httptest.NewRecorder()
	d.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["status"] != "sent" {
		t.Fatalf("out = %v", out)
	}
	// The audit trail is the proof the same notify.Service pipeline ran.
	trail := d.svc.AuditTrail("t1")
	if len(trail) != 1 {
		t.Fatalf("audit trail = %d records, want 1", len(trail))
	}
	if trail[0].TemplateID != "member-notification" || trail[0].To != "RSA-1" {
		t.Fatalf("record = %+v", trail[0])
	}
	if !strings.Contains(trail[0].Body, "clm-1") {
		t.Fatalf("body %q must reference the claim", trail[0].Body)
	}
}

// liveness.due maps onto the statutory liveness-reminder template.
func TestDaprLivenessDeliverySends(t *testing.T) {
	d, _ := newTestDeps(t)
	registerTemplates(d.svc)
	env := events.New(events.TopicLivenessDue, "t1", "RSA-9", "retiree",
		map[string]any{"rsa_id": "RSA-9", "status": "GRACE"})
	req := httptest.NewRequest(http.MethodPost, "/dapr/events/"+events.TopicLivenessDue,
		strings.NewReader(cloudEventBody(t, env)))
	rec := httptest.NewRecorder()
	d.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	trail := d.svc.AuditTrail("t1")
	if len(trail) != 1 || trail[0].TemplateID != "liveness-reminder" {
		t.Fatalf("trail = %+v", trail)
	}
}

// Poison payloads are acknowledged (200 skipped), never retried hot.
func TestDaprTopicDeliverySkipsBadPayload(t *testing.T) {
	d, _ := newTestDeps(t)
	registerTemplates(d.svc)
	env := events.New(events.TopicClaimDecided, "t1", "clm-1", "benefit",
		map[string]any{"unexpected": true})
	req := httptest.NewRequest(http.MethodPost, "/dapr/events/"+events.TopicClaimDecided,
		strings.NewReader(cloudEventBody(t, env)))
	rec := httptest.NewRecorder()
	d.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d — poison events must be acknowledged", rec.Code)
	}
	if got := len(d.svc.AuditTrail("t1")); got != 0 {
		t.Fatalf("audit trail = %d, want 0 (skip must not send)", got)
	}
}

// A malformed CloudEvent is a client error (400).
func TestDaprTopicDeliveryBadCloudEvent(t *testing.T) {
	d, _ := newTestDeps(t)
	req := httptest.NewRequest(http.MethodPost, "/dapr/events/"+events.TopicClaimDecided,
		strings.NewReader("{not json"))
	rec := httptest.NewRecorder()
	d.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

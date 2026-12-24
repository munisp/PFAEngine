package main

import (
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/webhk"
)

// TestWireDispatchBusToWebhooks proves the dev-mode backbone: an envelope
// published on the in-process bus (the fake producer side) reaches the
// webhook dispatcher and the sender is invoked for matching endpoints.
func TestWireDispatchBusToWebhooks(t *testing.T) {
	bus := events.NewBus()

	var mu sync.Mutex
	var calls []string
	sender := func(url string, payload []byte, sig string) (int, int, error) {
		mu.Lock()
		calls = append(calls, url)
		mu.Unlock()
		return 200, 1, nil
	}
	disp := webhk.NewDispatcher(sender)
	disp.Register(webhk.Endpoint{
		TenantID: "t1", URL: "https://hooks.example/x", Secret: "s",
		Events: []string{events.TopicKYCVerified},
	})
	wireDispatch(bus, disp)

	// Unsubscribed topic: no dispatch.
	bus.Publish(events.New(events.TopicReconException, "t1", "exc-1", "test", nil))
	if got := len(disp.Deliveries()); got != 0 {
		t.Fatalf("unexpected dispatch for unsubscribed topic: %d", got)
	}

	// Subscribed topic: dispatcher invoked exactly once.
	env := events.New(events.TopicKYCVerified, "t1", "ky-000001", "test",
		map[string]string{"member_id": "mem-1"})
	bus.Publish(env)

	ds := disp.Deliveries()
	if len(ds) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(ds))
	}
	if !ds[0].Delivered || ds[0].Event != events.TopicKYCVerified || ds[0].StatusCode != 200 {
		t.Fatalf("delivery = %+v", ds[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0] != "https://hooks.example/x" {
		t.Fatalf("sender calls = %v", calls)
	}
}

// TestWireDispatchCoversAllFourTopics guards the topic list against drift.
func TestWireDispatchCoversAllFourTopics(t *testing.T) {
	want := map[string]bool{
		events.TopicContributionPosted:   true,
		events.TopicKYCVerified:          true,
		events.TopicClaimDecided:         true,
		events.TopicTransferStateChanged: true,
	}
	if len(dispatchedTopics) != len(want) {
		t.Fatalf("dispatchedTopics = %v, want %d topics", dispatchedTopics, len(want))
	}
	for _, tp := range dispatchedTopics {
		if !want[tp] {
			t.Fatalf("unexpected topic %q", tp)
		}
	}
}

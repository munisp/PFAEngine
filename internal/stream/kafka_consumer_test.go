package stream

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

// KafkaConsumer must satisfy the Consumer seam services depend on.
var _ Consumer = KafkaConsumer{}

// TestGroupID pins the per-service consumer-group naming
// ("<service>-<topic>"): each service consuming the same topic gets an
// independent copy of the stream.
func TestGroupID(t *testing.T) {
	if got := groupID("member-svc", "kyc.verified"); got != "member-svc-kyc.verified" {
		t.Fatalf("groupID = %q, want member-svc-kyc.verified", got)
	}
}

// TestSubscribeStopsOnCancelledContext proves the consumer loop is
// resilient without a broker and shuts down with the caller's context:
// with an unreachable broker and a pre-cancelled ctx the reader goroutine
// must exit promptly (lazy connect, graceful shutdown) and never invoke
// the handler.
func TestSubscribeStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled: simulates shutdown during backoff/connect
	called := false
	before := runtime.NumGoroutine()
	Subscribe(ctx, "127.0.0.1:1", "kyc.verified", "member-svc", func(events.Envelope) { called = true })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runtime.NumGoroutine() > before {
		t.Fatalf("reader goroutine still running after ctx cancel (before=%d now=%d)", before, runtime.NumGoroutine())
	}
	if called {
		t.Fatal("handler invoked despite cancelled context and unreachable broker")
	}
}

package stream

// kafka_live_bench_test.go — Wave 31 (Track B): live throughput probe
// against a real broker. Gated on TEST_KAFKA_BROKERS (same convention
// as TestKafkaKeyedOrderingIntegration); skipped by default so unit
// runs stay hermetic. Recorded numbers live in docs/KAFKA-LIVE.md.
//
//	go test ./internal/stream/ -run TestKafkaLiveThroughput -v \
//	    -count 1  (with TEST_KAFKA_BROKERS=127.0.0.1:9092)
//
// Payload: a ~1KB FSPIOP-ish events.Envelope (mojaloop transfer
// committed shape), produced through the PRODUCTION Publisher with the
// default Wave-17 profile (batch 100, linger 10ms, lz4, acks=-1) and
// consumed with a fresh group. End-to-end latency includes the
// produce-side batch wait (BusAdapter semantics), which is exactly
// what platform consumers experience.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/munisp/pfaengine/internal/events"
)

func livePayload(pad int) map[string]any {
	return map[string]any{
		"transfer_id":      "7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d",
		"direction":        "IN",
		"rsa_pin":          "RSA1100223344",
		"amount_kobo":      125000,
		"currency":         "NGN",
		"counterparty":     "+2348012345678",
		"ledger_ref":       "mojaloop:in:7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d",
		"bulk_transfer_id": "",
		"ilp_condition":    "uE0A0MCvZv2lZjFlZGYwZGYwZGYwZGYwZGYwZGYwZGY",
		"pad":              strings.Repeat("x", pad),
	}
}

func TestKafkaLiveThroughput(t *testing.T) {
	brokers := os.Getenv("TEST_KAFKA_BROKERS")
	if brokers == "" {
		t.Skip("set TEST_KAFKA_BROKERS to run the live throughput probe")
	}
	const n = 20000
	topic := fmt.Sprintf("pfaengine.bench.%d", time.Now().UnixNano())
	ctx := context.Background()

	// Calibrate the padding so the marshalled envelope is ~1KB.
	probe := events.New(topic, "tenant-ng-lagos", "agg-0", "live-bench", livePayload(600))
	raw, _ := json.Marshal(probe)
	pad := 600 + (1024 - len(raw))
	probe = events.New(topic, "tenant-ng-lagos", "agg-0", "live-bench", livePayload(pad))
	raw, _ = json.Marshal(probe)
	wireBytes := len(raw)
	t.Logf("payload_bytes=%d n=%d topic=%s", wireBytes, n, topic)

	pub := NewPublisher(brokers)

	// Sequential single-caller sample: documents the synchronous
	// per-call BusAdapter cost (one batch per Publish + linger) so the
	// concurrent headline number is not misread as the single-goroutine
	// expectation. Kept short — credits are finite.
	const seqN = 500
	seqStart := time.Now()
	for i := 0; i < seqN; i++ {
		e := events.New(topic, "tenant-ng-lagos", fmt.Sprintf("seq-%d", i), "live-bench", livePayload(pad))
		if err := pub.Publish(ctx, e); err != nil {
			t.Fatalf("sequential produce %d: %v", i, err)
		}
	}
	seqDur := time.Since(seqStart)
	t.Logf("produce (1 caller): %d msgs in %s = %.0f msg/s — synchronous per-call cost",
		seqN, seqDur.Round(time.Millisecond), float64(seqN)/seqDur.Seconds())

	// Concurrent produce: how real services fill batches (many engine
	// goroutines share the per-topic writer). 32 callers x n/32.
	const workers = 32
	per := n / workers
	start := time.Now()
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			var firstErr error
			for i := 0; i < per && firstErr == nil; i++ {
				e := events.New(topic, "tenant-ng-lagos", fmt.Sprintf("agg-%d", (w*per+i)%64), "live-bench", livePayload(pad))
				firstErr = pub.Publish(ctx, e)
			}
			errCh <- firstErr
		}(w)
	}
	for w := 0; w < workers; w++ {
		if err := <-errCh; err != nil {
			t.Fatalf("produce worker: %v", err)
		}
	}
	prodDur := time.Since(start)
	pub.Close()
	t.Logf("produce (%d callers): %d msgs in %s = %.0f msg/s (%.1f MB/s payload)",
		workers, n, prodDur.Round(time.Millisecond), float64(n)/prodDur.Seconds(),
		float64(n)*float64(wireBytes)/prodDur.Seconds()/1e6)

	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  strings.Split(brokers, ","),
		Topic:    topic,
		GroupID:  "bench-" + topic, // fresh group -> from first offset
		MinBytes: 1, MaxBytes: 10 << 20,
		WatchPartitionChanges: true,
	})
	defer r.Close()
	total := n + seqN
	lat := make([]time.Duration, 0, total)
	got := 0
	cstart := time.Now()
	deadline := time.Now().Add(3 * time.Minute)
	for got < total && time.Now().Before(deadline) {
		m, err := r.FetchMessage(ctx)
		if err != nil {
			t.Fatalf("consume %d: %v", got, err)
		}
		var e events.Envelope
		if err := json.Unmarshal(m.Value, &e); err == nil {
			lat = append(lat, time.Since(e.OccurredAt))
		}
		got++
		if got%1000 == 0 {
			_ = r.CommitMessages(ctx, m)
		}
	}
	consDur := time.Since(cstart)
	if got != total {
		t.Fatalf("consumed %d of %d before deadline", got, total)
	}
	t.Logf("consume: %d msgs in %s = %.0f msg/s", got, consDur.Round(time.Millisecond), float64(got)/consDur.Seconds())
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	t.Logf("drain e2e latency p50=%s p99=%s max=%s (HARNESSE ARTIFACT: consume started after produce, so this is mostly log dwell, not steady-state latency)",
		lat[len(lat)/2].Round(time.Microsecond), lat[len(lat)*99/100].Round(time.Microsecond), lat[len(lat)-1].Round(time.Microsecond))

	// Steady-state phase: produce and consume CONCURRENTLY, so the
	// latency is publish→deliver under load (batch linger included),
	// not harness dwell. The topic is warmed first so the consumer
	// group has a partition before the workers start; reads run in the
	// main goroutine under a bounded deadline so the suite never hangs.
	const steady = 3000
	steadyTopic := fmt.Sprintf("pfaengine.bench.steady.%d", time.Now().UnixNano())
	spub := NewPublisher(brokers)
	warm := events.New(steadyTopic, "tenant-ng-lagos", "agg-0", "live-bench", livePayload(pad))
	if err := spub.Publish(ctx, warm); err != nil {
		t.Fatalf("steady warmup: %v", err)
	}
	sr := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  strings.Split(brokers, ","),
		Topic:    steadyTopic,
		GroupID:  "bench-" + steadyTopic,
		MinBytes: 1, MaxBytes: 10 << 20,
		WatchPartitionChanges: true,
	})
	defer sr.Close()
	const sworkers = 16
	serrCh := make(chan error, sworkers)
	for w := 0; w < sworkers; w++ {
		go func(w int) {
			var firstErr error
			for i := 0; i < steady/sworkers && firstErr == nil; i++ {
				e := events.New(steadyTopic, "tenant-ng-lagos", fmt.Sprintf("agg-%d", (w*97+i)%64), "live-bench", livePayload(pad))
				firstErr = spub.Publish(ctx, e)
			}
			serrCh <- firstErr
		}(w)
	}
	// Integer division: workers publish sworkers*(steady/sworkers)
	// messages plus the one warmup message — that is the real expected
	// count, not `steady`.
	expected := sworkers*(steady/sworkers) + 1
	slat := make([]time.Duration, 0, expected)
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Minute)
	defer rcancel()
	sgot := 0
	for sgot < expected {
		m, err := sr.FetchMessage(rctx)
		if err != nil {
			t.Logf("steady consume stopped after %d/%d: %v", sgot, expected, err)
			break
		}
		var e events.Envelope
		if err := json.Unmarshal(m.Value, &e); err == nil {
			slat = append(slat, time.Since(e.OccurredAt))
		}
		sgot++
		if sgot%100 == 0 {
			_ = sr.CommitMessages(ctx, m)
		}
	}
	for w := 0; w < sworkers; w++ {
		if err := <-serrCh; err != nil {
			t.Fatalf("steady produce: %v", err)
		}
	}
	spub.Close()
	if len(slat) < expected/2 {
		t.Fatalf("steady phase delivered only %d of %d", len(slat), expected)
	}
	sort.Slice(slat, func(i, j int) bool { return slat[i] < slat[j] })
	t.Logf("steady-state e2e latency (16 concurrent producers, %d samples): p50=%s p99=%s max=%s",
		len(slat), slat[len(slat)/2].Round(time.Microsecond), slat[len(slat)*99/100].Round(time.Microsecond), slat[len(slat)-1].Round(time.Microsecond))
}

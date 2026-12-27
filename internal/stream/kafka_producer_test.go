package stream

import (
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
)

// TestEnvIntOrFailClosed pins the fail-closed contract: unset,
// malformed, and out-of-range env values all fall back to the default
// (never panic, never honor garbage).
func TestEnvIntOrFailClosed(t *testing.T) {
	const name = "TEST_STREAM_ENVINTOR"
	cases := []struct {
		raw  string
		want int
	}{
		{"", 42},       // unset -> default
		{"abc", 42},    // malformed -> default
		{"7x", 42},     // malformed -> default
		{"0", 42},      // below min -> default
		{"100001", 42}, // above max -> default
		{"50", 50},     // valid
		{" 50 ", 50},   // whitespace tolerated
	}
	for _, c := range cases {
		t.Setenv(name, c.raw)
		if got := envIntOr(name, 42, 1, 100000); got != c.want {
			t.Fatalf("envIntOr(%q) = %d, want %d", c.raw, got, c.want)
		}
	}
}

// TestPublisherDefaults verifies the Wave-17 producer profile with no
// env set: batch 100, linger 10ms, acks=all, lz4 compression.
func TestPublisherDefaults(t *testing.T) {
	p := NewPublisher("127.0.0.1:9092")
	defer p.Close()

	w := p.writerFor("ledger.entry.posted")
	if w.BatchSize != defaultBatchSize {
		t.Fatalf("BatchSize = %d, want %d", w.BatchSize, defaultBatchSize)
	}
	if w.BatchTimeout != 10*time.Millisecond {
		t.Fatalf("BatchTimeout = %v, want 10ms", w.BatchTimeout)
	}
	if w.RequiredAcks != kafka.RequireAll {
		t.Fatalf("RequiredAcks = %v, want RequireAll(-1)", w.RequiredAcks)
	}
	if w.Compression != kafka.Lz4 {
		t.Fatalf("Compression = %v, want lz4", w.Compression)
	}
	// Writers are memoized per topic.
	if got := p.writerFor("ledger.entry.posted"); got != w {
		t.Fatal("writerFor did not memoize the per-topic writer")
	}
}

// TestPublisherEnvOverrides verifies env knobs override the defaults
// and malformed values fail closed to them.
func TestPublisherEnvOverrides(t *testing.T) {
	t.Run("valid overrides", func(t *testing.T) {
		t.Setenv(envBatchSize, "500")
		t.Setenv(envBatchTimeoutMS, "25")
		t.Setenv(envRequiredAcks, "1")
		p := NewPublisher("127.0.0.1:9092")
		defer p.Close()
		w := p.writerFor("contribution.posted")
		if w.BatchSize != 500 || w.BatchTimeout != 25*time.Millisecond || w.RequiredAcks != kafka.RequireOne {
			t.Fatalf("overrides not applied: size=%d timeout=%v acks=%v",
				w.BatchSize, w.BatchTimeout, w.RequiredAcks)
		}
	})

	t.Run("malformed overrides fail closed", func(t *testing.T) {
		t.Setenv(envBatchSize, "not-a-number")
		t.Setenv(envBatchTimeoutMS, "-5")
		t.Setenv(envRequiredAcks, "7")
		p := NewPublisher("127.0.0.1:9092")
		defer p.Close()
		w := p.writerFor("contribution.posted")
		if w.BatchSize != defaultBatchSize ||
			w.BatchTimeout != time.Duration(defaultBatchTimeoutMS)*time.Millisecond ||
			w.RequiredAcks != kafka.RequiredAcks(defaultRequiredAcks) {
			t.Fatalf("malformed env not fail-closed: size=%d timeout=%v acks=%v",
				w.BatchSize, w.BatchTimeout, w.RequiredAcks)
		}
	})
}

// TestCompressionFromEnv verifies the Wave-31 codec knob: valid values
// map to the kafka-go codec, empty defaults to lz4, unknown values fail
// closed to lz4.
func TestCompressionFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want kafka.Compression
	}{
		{"", kafka.Lz4},
		{"lz4", kafka.Lz4},
		{"LZ4", kafka.Lz4},
		{"snappy", kafka.Snappy},
		{"gzip", kafka.Gzip},
		{"zstd", kafka.Zstd},
		{"none", 0},
		{"off", 0},
		{"brotli", kafka.Lz4}, // unknown: fail-closed to the default
	}
	for _, c := range cases {
		t.Setenv(envCompression, c.raw)
		if got := compressionFromEnv(); got != c.want {
			t.Fatalf("compressionFromEnv(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}

// TestPublisherCompressionOverride verifies the knob lands on the
// per-topic writer.
func TestPublisherCompressionOverride(t *testing.T) {
	t.Setenv(envCompression, "zstd")
	p := NewPublisher("127.0.0.1:9092")
	defer p.Close()
	if w := p.writerFor("ledger.entry.posted"); w.Compression != kafka.Zstd {
		t.Fatalf("Compression = %v, want zstd", w.Compression)
	}
}

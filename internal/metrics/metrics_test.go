package metrics

import (
	"strings"
	"testing"
)

func TestCounterIncAndAdd(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("test_total", "test counter", "method", "status")
	c.With("GET", "2xx").Inc()
	c.With("GET", "2xx").Add(4)
	c.With("POST", "5xx").Inc()

	var b strings.Builder
	r.Write(&b)
	out := b.String()
	for _, want := range []string{
		"# HELP test_total test counter",
		"# TYPE test_total counter",
		`test_total{method="GET",status="2xx"} 5`,
		`test_total{method="POST",status="5xx"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("exposition missing %q\n---\n%s", want, out)
		}
	}
}

func TestGauge(t *testing.T) {
	r := NewRegistry()
	g := r.Gauge("in_flight", "requests in flight")
	g.With().Inc()
	g.With().Inc()
	g.With().Dec()
	if got := g.With().Value(); got != 1 {
		t.Fatalf("gauge = %d, want 1", got)
	}
	g.With().Set(42)
	var b strings.Builder
	r.Write(&b)
	if !strings.Contains(b.String(), "in_flight{} 42") {
		t.Errorf("exposition missing gauge:\n%s", b.String())
	}
}

func TestHistogramBuckets(t *testing.T) {
	r := NewRegistry()
	h := r.Histogram("latency_seconds", "latency", []float64{0.1, 0.5, 1}, "route")
	h.With("/x").Observe(0.05) // buckets 0.1, 0.5, 1
	h.With("/x").Observe(0.3)  // buckets 0.5, 1
	h.With("/x").Observe(2.0)  // +Inf only

	var b strings.Builder
	r.Write(&b)
	out := b.String()
	for _, want := range []string{
		"# TYPE latency_seconds histogram",
		`latency_seconds_bucket{route="/x",le="0.1"} 1`,
		`latency_seconds_bucket{route="/x",le="0.5"} 2`,
		`latency_seconds_bucket{route="/x",le="1"} 2`,
		`latency_seconds_bucket{route="/x",le="+Inf"} 3`,
		`latency_seconds_count{route="/x"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("exposition missing %q\n---\n%s", want, out)
		}
	}
	if got := h.With("/x").Sum(); got < 2.34 || got > 2.36 {
		t.Errorf("sum = %v, want ~2.35", got)
	}
}

func TestLabelEscaping(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("esc_total", "escaping", "route")
	c.With(`/weird"path` + "\n" + `x`).Inc()
	var b strings.Builder
	r.Write(&b)
	if !strings.Contains(b.String(), `esc_total{route="/weird\"path\nx"} 1`) {
		t.Errorf("labels not escaped:\n%s", b.String())
	}
}

func TestArityMismatchPanics(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("arity_total", "arity", "a", "b")
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on label arity mismatch")
		}
	}()
	c.With("only-one")
}

func TestDefaultBucketsSorted(t *testing.T) {
	r := NewRegistry()
	h := r.Histogram("d_seconds", "d", []float64{1, 0.05, 0.5})
	h.With().Observe(0.2)
	var b strings.Builder
	r.Write(&b)
	out := b.String()
	i05 := strings.Index(out, `le="0.05"`)
	i5 := strings.Index(out, `le="0.5"`)
	i1 := strings.Index(out, `le="1"`)
	if !(i05 >= 0 && i05 < i5 && i5 < i1) {
		t.Errorf("buckets not sorted in exposition:\n%s", out)
	}
}

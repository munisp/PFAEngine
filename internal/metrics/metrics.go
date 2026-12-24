// Package metrics is a dependency-light metrics registry for PFAEngine
// services (NFR-observability). go.mod deliberately has no Prometheus
// client dependency, so this package implements the minimal Prometheus
// text-exposition surface the platform needs: labelled counters, gauges,
// and histograms with fixed buckets, all safe for concurrent use via
// atomics, exposable in the Prometheus text format for scraping.
//
// The registry is intentionally small — it is NOT a general Prometheus
// client. It supports exactly the metric shapes the shared httpsrv
// instrumentation (internal/httpsrv/metrics.go) emits, plus ad-hoc
// service counters. If the platform later adopts the upstream Prometheus
// client, the http.Handler returned by Registry.Handler can be swapped
// for promhttp.Handler without touching instrumentation call sites.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// DefaultBuckets are latency buckets (seconds) tuned for JSON API serving:
// sub-10ms fast paths through to multi-second reporting endpoints.
var DefaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Counter is a monotonically increasing metric instance (one label set).
type Counter struct {
	v atomic.Int64
}

// Inc adds 1 to the counter.
func (c *Counter) Inc() { c.v.Add(1) }

// Add adds delta (must be >= 0) to the counter.
func (c *Counter) Add(delta int64) { c.v.Add(delta) }

// Value returns the current counter value.
func (c *Counter) Value() int64 { return c.v.Load() }

// Gauge is a metric instance that can go up and down.
type Gauge struct {
	v atomic.Int64
}

// Inc adds 1 to the gauge.
func (g *Gauge) Inc() { g.v.Add(1) }

// Dec subtracts 1 from the gauge.
func (g *Gauge) Dec() { g.v.Add(-1) }

// Add adds delta to the gauge.
func (g *Gauge) Add(delta int64) { g.v.Add(delta) }

// Set sets the gauge to v.
func (g *Gauge) Set(v int64) { g.v.Store(v) }

// Value returns the current gauge value.
func (g *Gauge) Value() int64 { return g.v.Load() }

// Histogram samples observations into fixed cumulative buckets.
type Histogram struct {
	buckets []float64
	counts  []atomic.Int64 // len(buckets); counts[i] = observations <= buckets[i]
	sumBits atomic.Uint64  // math.Float64bits of the running sum
	count   atomic.Int64
}

// Observe records v in the histogram.
func (h *Histogram) Observe(v float64) {
	for i, b := range h.buckets {
		if v <= b {
			h.counts[i].Add(1)
		}
	}
	h.count.Add(1)
	for {
		old := h.sumBits.Load()
		if h.sumBits.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

// Count returns the number of observations.
func (h *Histogram) Count() int64 { return h.count.Load() }

// Sum returns the sum of all observations.
func (h *Histogram) Sum() float64 { return math.Float64frombits(h.sumBits.Load()) }

// kind enumerates metric family types.
type kind int

const (
	kindCounter kind = iota
	kindGauge
	kindHistogram
)

func (k kind) promType() string {
	switch k {
	case kindCounter:
		return "counter"
	case kindGauge:
		return "gauge"
	default:
		return "histogram"
	}
}

// family is a named metric family: fixed label names, many label-value sets.
type family struct {
	name    string
	help    string
	kind    kind
	labels  []string
	buckets []float64 // histograms only

	mu         sync.Mutex
	counters   map[string]*Counter   // key: encoded label values
	gauges     map[string]*Gauge     // key: encoded label values
	histograms map[string]*Histogram // key: encoded label values
}

// labelKey encodes label values into a map key. Unit separators cannot
// appear in HTTP-derived values we feed in, and worst case a collision
// merely merges series.
func labelKey(values []string) string { return strings.Join(values, "\x1f") }

// CounterVec is a labelled counter family.
type CounterVec struct{ f *family }

// With returns the counter for the given label values (one per label name
// declared at creation). It panics on arity mismatch — a programming error.
func (cv *CounterVec) With(values ...string) *Counter {
	f := cv.f
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s has %d labels, got %d values", f.name, len(f.labels), len(values)))
	}
	key := labelKey(values)
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.counters[key]
	if !ok {
		c = &Counter{}
		f.counters[key] = c
	}
	return c
}

// GaugeVec is a labelled gauge family.
type GaugeVec struct{ f *family }

// With returns the gauge for the given label values.
func (gv *GaugeVec) With(values ...string) *Gauge {
	f := gv.f
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s has %d labels, got %d values", f.name, len(f.labels), len(values)))
	}
	key := labelKey(values)
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.gauges[key]
	if !ok {
		g = &Gauge{}
		f.gauges[key] = g
	}
	return g
}

// HistogramVec is a labelled histogram family with fixed buckets.
type HistogramVec struct{ f *family }

// With returns the histogram for the given label values.
func (hv *HistogramVec) With(values ...string) *Histogram {
	f := hv.f
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s has %d labels, got %d values", f.name, len(f.labels), len(values)))
	}
	key := labelKey(values)
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.histograms[key]
	if !ok {
		h = &Histogram{buckets: f.buckets, counts: make([]atomic.Int64, len(f.buckets))}
		f.histograms[key] = h
	}
	return h
}

// Registry is a collection of metric families exposable as Prometheus text.
type Registry struct {
	mu       sync.Mutex
	families map[string]*family
	order    []string // registration order for deterministic output
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{families: map[string]*family{}}
}

func (r *Registry) register(name, help string, k kind, buckets []float64, labels []string) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.families[name]; ok {
		if f.kind != k {
			panic("metrics: family " + name + " re-registered with different type")
		}
		return f
	}
	f := &family{
		name:    name,
		help:    help,
		kind:    k,
		labels:  append([]string(nil), labels...),
		buckets: append([]float64(nil), buckets...),
	}
	switch k {
	case kindCounter:
		f.counters = map[string]*Counter{}
	case kindGauge:
		f.gauges = map[string]*Gauge{}
	default:
		sort.Float64s(f.buckets)
		f.histograms = map[string]*Histogram{}
	}
	r.families[name] = f
	r.order = append(r.order, name)
	return f
}

// Counter returns (creating if needed) a labelled counter family.
func (r *Registry) Counter(name, help string, labels ...string) *CounterVec {
	return &CounterVec{f: r.register(name, help, kindCounter, nil, labels)}
}

// Gauge returns (creating if needed) a labelled gauge family.
func (r *Registry) Gauge(name, help string, labels ...string) *GaugeVec {
	return &GaugeVec{f: r.register(name, help, kindGauge, nil, labels)}
}

// Histogram returns (creating if needed) a labelled histogram family with
// the given fixed buckets (seconds for latency metrics).
func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *HistogramVec {
	if len(buckets) == 0 {
		buckets = DefaultBuckets
	}
	return &HistogramVec{f: r.register(name, help, kindHistogram, buckets, labels)}
}

// escapeLabel renders a label value for the text exposition format.
func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

// labelPairs renders {k="v",...} for a key against the family label names.
func (f *family) labelPairs(key string, extra ...[2]string) string {
	values := strings.Split(key, "\x1f")
	var b strings.Builder
	b.WriteByte('{')
	first := true
	write := func(k, v string) {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabel(v))
		b.WriteByte('"')
	}
	for i, ln := range f.labels {
		if i < len(values) {
			write(ln, values[i])
		}
	}
	for _, kv := range extra {
		write(kv[0], kv[1])
	}
	b.WriteByte('}')
	return b.String()
}

// formatFloat renders bucket bounds and sums in Prometheus-compatible form.
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Write renders the full registry in Prometheus text-exposition format
// (version 0.0.4), deterministically ordered by registration.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	families := make([]*family, 0, len(r.order))
	for _, name := range r.order {
		families = append(families, r.families[name])
	}
	r.mu.Unlock()

	for _, f := range families {
		if f.help != "" {
			fmt.Fprintf(w, "# HELP %s %s\n", f.name, f.help)
		}
		fmt.Fprintf(w, "# TYPE %s %s\n", f.name, f.kind.promType())
		f.mu.Lock()
		switch f.kind {
		case kindCounter:
			keys := sortedKeys(f.counters)
			for _, key := range keys {
				fmt.Fprintf(w, "%s%s %d\n", f.name, f.labelPairs(key), f.counters[key].Value())
			}
		case kindGauge:
			keys := sortedKeys(f.gauges)
			for _, key := range keys {
				fmt.Fprintf(w, "%s%s %d\n", f.name, f.labelPairs(key), f.gauges[key].Value())
			}
		case kindHistogram:
			keys := sortedKeys(f.histograms)
			for _, key := range keys {
				h := f.histograms[key]
				for i, b := range h.buckets {
					fmt.Fprintf(w, "%s_bucket%s %d\n", f.name,
						f.labelPairs(key, [2]string{"le", formatFloat(b)}), h.counts[i].Load())
				}
				fmt.Fprintf(w, "%s_bucket%s %d\n", f.name,
					f.labelPairs(key, [2]string{"le", "+Inf"}), h.count.Load())
				fmt.Fprintf(w, "%s_sum%s %s\n", f.name, f.labelPairs(key), formatFloat(h.Sum()))
				fmt.Fprintf(w, "%s_count%s %d\n", f.name, f.labelPairs(key), h.count.Load())
			}
		}
		f.mu.Unlock()
	}
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

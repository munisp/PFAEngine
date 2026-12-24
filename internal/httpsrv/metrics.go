// Metrics/observability wiring for the shared HTTP service layer (new file;
// no changes to the existing httpsrv sources). Provides:
//
//   - Metrics(reg, service): middleware recording per-route request counts,
//     latency histograms (fixed buckets), and status-class counters.
//   - MetricsHandler(reg): the Prometheus text-exposition endpoint handler.
//   - (*Server).InstrumentMetrics(reg): opt-in, env-driven wiring that mounts
//     the /metrics endpoint on the server's root mux (alongside /healthz and
//     /readyz, so it needs neither tenant nor auth claims) and wraps the
//     server handler with the metrics middleware.
//
// Environment:
//
//	METRICS_ENABLED  default on; set to 0/false/off/no to disable entirely.
//	METRICS_PATH     default /metrics.
//
// The /metrics endpoint is mounted outside any tenant/auth middleware, like
// the health probes. Deployments MUST exclude it from external ingress (see
// the gateway allowlist) and expose it only to the internal scrape network.
//
// Central wiring note: httpsrv.New builds its mux internally and this file
// must not modify existing sources, so services opt in via
// InstrumentMetrics (or a one-line call inside New — see docs/OBSERVABILITY.md).
package httpsrv

import (
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/munisp/pfaengine/internal/metrics"
)

// Env names for metrics configuration.
const (
	EnvMetricsEnabled = "METRICS_ENABLED"
	EnvMetricsPath    = "METRICS_PATH"
)

// MetricsEnabled reports whether metrics wiring is active (default on).
func MetricsEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(Getenv(EnvMetricsEnabled, ""))) {
	case "0", "false", "off", "no", "disabled":
		return false
	default:
		return true
	}
}

// MetricsPath returns the configured exposition path (default /metrics),
// always with a leading slash.
func MetricsPath() string {
	p := strings.TrimSpace(Getenv(EnvMetricsPath, "/metrics"))
	if p == "" {
		p = "/metrics"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// metricsRegistry is the process-wide registry used by InstrumentMetrics
// when no explicit registry is supplied. Services that need their own
// registry can pass one to Metrics/InstrumentMetrics directly.
var (
	registryOnce     sync.Once
	defaultRegistryV *metrics.Registry
)

// MetricsRegistry returns the process-wide default metrics registry shared
// by all services instrumented through this package.
func MetricsRegistry() *metrics.Registry {
	registryOnce.Do(func() { defaultRegistryV = metrics.NewRegistry() })
	return defaultRegistryV
}

// statusRecorder captures the response status code (default 200) for the
// status-class counter.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher passthrough so streaming/SSE handlers keep
// working behind the middleware.
func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// statusClass buckets a status code as "2xx", "4xx", etc.
func statusClass(code int) string {
	if code <= 0 {
		code = http.StatusOK
	}
	return string(rune('0'+code/100)) + "xx"
}

// routeLabel derives a bounded-cardinality route label. ServeMux patterns
// (r.Pattern) are only populated on the request instance the inner mux
// dispatches, which this outer middleware cannot observe; so the label is
// the request path with identifier-looking segments (anything containing a
// digit, or very long tokens) collapsed to "{id}". This yields labels like
// /api/v1/members/{id}/balance while bounding cardinality.
func routeLabel(r *http.Request) string {
	if p := r.Pattern; p != "" && p != "/" {
		if i := strings.IndexByte(p, ' '); i >= 0 {
			return p[i+1:]
		}
		return p
	}
	path := r.URL.Path
	if path == "" {
		return "/"
	}
	segs := strings.Split(path, "/")
	for i, s := range segs {
		if looksLikeID(s) {
			segs[i] = "{id}"
		}
	}
	return strings.Join(segs, "/")
}

// looksLikeID reports whether a path segment looks like an entity identifier
// (all digits, a mixed alphanumeric token of length >= 4 — RSA PINs, UUIDs —
// or a very long token). Short segments like "v1" (API versions) and the
// fund IDs I–IV are kept: their cardinality is bounded.
func looksLikeID(s string) bool {
	if len(s) > 24 {
		return true
	}
	digit, alpha := false, false
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			digit = true
		case unicode.IsLetter(r):
			alpha = true
		}
	}
	if digit && !alpha {
		return true // purely numeric ID
	}
	return digit && len(s) >= 4
}

// Metrics returns middleware recording, per route+method:
//
//	pfaengine_http_requests_total{service,route,method,status}   counter
//	pfaengine_http_request_duration_seconds{service,route,method} histogram
//	pfaengine_http_requests_in_flight{service}                   gauge
func Metrics(reg *metrics.Registry, service string) Middleware {
	if service == "" {
		service = "unknown"
	}
	requests := reg.Counter("pfaengine_http_requests_total",
		"HTTP requests by service, route, method and status class.",
		"service", "route", "method", "status")
	latency := reg.Histogram("pfaengine_http_request_duration_seconds",
		"HTTP request latency in seconds by service, route and method.",
		metrics.DefaultBuckets, "service", "route", "method")
	inFlight := reg.Gauge("pfaengine_http_requests_in_flight",
		"HTTP requests currently being served.", "service")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			g := inFlight.With(service)
			g.Inc()
			start := time.Now()
			sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				g.Dec()
				route := routeLabel(r)
				latency.With(service, route, r.Method).Observe(time.Since(start).Seconds())
				requests.With(service, route, r.Method, statusClass(sr.status)).Inc()
			}()
			next.ServeHTTP(sr, r)
		})
	}
}

// MetricsHandler returns the Prometheus text-exposition endpoint handler.
func MetricsHandler(reg *metrics.Registry) http.Handler { return reg.Handler() }

// InstrumentMetrics wires metrics into an already-constructed Server when
// METRICS_ENABLED allows it: the exposition endpoint is mounted on the
// server's root mux (next to /healthz and /readyz, outside tenant/auth
// middleware) at METRICS_PATH, and the server handler chain is wrapped with
// the metrics middleware. It is a no-op when metrics are disabled, when reg
// is nil, or when the server handler is not the expected root mux. Passing
// nil reg uses the shared MetricsRegistry.
func (s *Server) InstrumentMetrics(reg *metrics.Registry) {
	if !MetricsEnabled() {
		return
	}
	if reg == nil {
		reg = MetricsRegistry()
	}
	mux, ok := s.srv.Handler.(*http.ServeMux)
	if !ok {
		return
	}
	mux.Handle("GET "+MetricsPath(), MetricsHandler(reg))
	s.srv.Handler = Metrics(reg, s.name)(mux)
}

// instrumentMetricsDefault is the central-wiring hook for httpsrv.New: a
// one-line call after the http.Server is constructed gives every service
// using httpsrv a /metrics endpoint automatically:
//
//	s.srv = &http.Server{ ... }
//	s.instrumentMetricsDefault()
func (s *Server) instrumentMetricsDefault() { s.InstrumentMetrics(nil) }

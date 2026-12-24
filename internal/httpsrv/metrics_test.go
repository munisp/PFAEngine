package httpsrv

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/metrics"
)

func TestMetricsEnabledDefault(t *testing.T) {
	t.Setenv(EnvMetricsEnabled, "")
	if !MetricsEnabled() {
		t.Fatal("metrics should default to enabled")
	}
	for _, v := range []string{"0", "false", "off", "NO"} {
		t.Setenv(EnvMetricsEnabled, v)
		if MetricsEnabled() {
			t.Fatalf("METRICS_ENABLED=%q should disable metrics", v)
		}
	}
}

func TestMetricsPathDefault(t *testing.T) {
	t.Setenv(EnvMetricsPath, "")
	if got := MetricsPath(); got != "/metrics" {
		t.Fatalf("default path = %q, want /metrics", got)
	}
	t.Setenv(EnvMetricsPath, "internal/metrics")
	if got := MetricsPath(); got != "/internal/metrics" {
		t.Fatalf("normalised path = %q", got)
	}
}

func TestMetricsMiddlewareRecords(t *testing.T) {
	t.Setenv(EnvMetricsEnabled, "true")
	reg := metrics.NewRegistry()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	h := Metrics(reg, "test-svc")(inner)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/members/PEN123456/balance", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)

	var b strings.Builder
	reg.Write(&b)
	out := b.String()
	for _, want := range []string{
		`pfaengine_http_requests_total{service="test-svc",route="/api/v1/members/{id}/balance",method="GET",status="2xx"} 1`,
		`pfaengine_http_request_duration_seconds_count{service="test-svc",route="/api/v1/members/{id}/balance",method="GET"} 1`,
		`pfaengine_http_requests_in_flight{service="test-svc"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("exposition missing %q\n---\n%s", want, out)
		}
	}
}

func TestInstrumentMetricsMountsEndpoint(t *testing.T) {
	t.Setenv(EnvMetricsEnabled, "true")
	t.Setenv(EnvMetricsPath, "")
	reg := metrics.NewRegistry()
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	s := New("svc-metrics", "127.0.0.1:0", api)
	s.InstrumentMetrics(reg)
	ts := httptest.NewServer(s.srv.Handler)
	t.Cleanup(ts.Close)

	// Generate traffic so the middleware has observations.
	resp, err := http.Get(ts.URL + "/api/v1/anything")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp, err = http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status = %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("/metrics content-type = %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "pfaengine_http_requests_total") {
		t.Fatalf("/metrics body missing counter:\n%s", body)
	}
}

func TestInstrumentMetricsDisabledIsNoOp(t *testing.T) {
	t.Setenv(EnvMetricsEnabled, "off")
	s := New("svc-off", "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	s.InstrumentMetrics(nil)
	ts := httptest.NewServer(s.srv.Handler)
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// Disabled: no endpoint mounted; request falls through to the app handler
	// (which returns 200 here) — crucially NOT the metrics exposition.
	if resp.Header.Get("Content-Type") == "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatal("metrics endpoint should not be mounted when disabled")
	}
}

func TestRouteLabelSanitisesIDs(t *testing.T) {
	cases := map[string]string{
		"/api/v1/members/PEN0042/balance":                    "/api/v1/members/{id}/balance",
		"/api/v1/cases/9f8c1d2e-7b4a-4e21-9c33-0ab12cd34ef5": "/api/v1/cases/{id}",
		"/api/v1/funds/II/nav":                               "/api/v1/funds/II/nav",
		"/healthz":                                           "/healthz",
	}
	for in, want := range cases {
		req := httptest.NewRequest(http.MethodGet, in, nil)
		if got := routeLabel(req); got != want {
			t.Errorf("routeLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// SampleExposition documents the exact text format a Prometheus scrape of
// /metrics returns (kept in sync by the assertions above).
func TestSampleExposition(t *testing.T) {
	reg := metrics.NewRegistry()
	h := Metrics(reg, "member-svc")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/members/m-1/balance", nil))
	var b strings.Builder
	reg.Write(&b)
	t.Logf("sample /metrics exposition:\n%s", b.String())
}

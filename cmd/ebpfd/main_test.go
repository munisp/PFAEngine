package main

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsHandlerNoOp(t *testing.T) {
	// No-op mode (the sandbox case): counters zero, enabled flag clear.
	c := &counters{}
	rec := httptest.NewRecorder()
	c.metricsHandler(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Result().Body)
	out := string(body)

	for _, want := range []string{
		"ebpfd_up 1",
		"ebpfd_bpf_enabled 0",
		"ebpfd_xdp_packets_total 0",
		"ebpfd_xdp_dropped_total 0",
		"ebpfd_tcp_connect_events_total 0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q:\n%s", want, out)
		}
	}
	if ct := rec.Result().Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
}

func TestMetricsHandlerLiveSnapshot(t *testing.T) {
	c := &counters{}
	c.bpfEnabled.Store(true)
	c.flowEvents.Store(41)
	c.xdpCounters = func() (uint64, uint64, error) { return 1000, 7, nil }

	rec := httptest.NewRecorder()
	c.metricsHandler(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Result().Body)
	out := string(body)

	for _, want := range []string{
		"ebpfd_bpf_enabled 1",
		"ebpfd_xdp_packets_total 1000",
		"ebpfd_xdp_dropped_total 7",
		"ebpfd_tcp_connect_events_total 41",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q:\n%s", want, out)
		}
	}
}

func TestMetricsHandlerCounterReadFailureDegrades(t *testing.T) {
	// A failing counter read (map closed, etc.) must not break the scrape —
	// the metric reports its last known (zero) value.
	c := &counters{}
	c.bpfEnabled.Store(true)
	c.xdpCounters = func() (uint64, uint64, error) {
		return 0, 0, io.ErrUnexpectedEOF
	}
	rec := httptest.NewRecorder()
	c.metricsHandler(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Result().Body)
	if !strings.Contains(string(body), "ebpfd_xdp_packets_total 0") {
		t.Errorf("expected zeroed packet counter on read failure:\n%s", body)
	}
}

func TestHealthHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	healthHandler(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 200 {
		t.Errorf("healthz status = %d, want 200", rec.Code)
	}
}

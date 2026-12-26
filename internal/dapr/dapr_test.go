package dapr

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

// clientFor points a Client at the httptest fake sidecar.
func clientFor(t *testing.T, ts *httptest.Server) *Client {
	t.Helper()
	port, err := strconv.Atoi(strings.Split(ts.URL, ":")[2])
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return NewClient(Config{HTTPPort: port, AppID: "app-a", Timeout: 2 * time.Second})
}

func TestConfigFromEnvDisabled(t *testing.T) {
	t.Setenv("DAPR_HTTP_PORT", "")
	t.Setenv("DAPR_APP_ID", "")
	t.Setenv("DAPR_TIMEOUT_MS", "")
	cfg := ConfigFromEnv()
	if cfg.Enabled() {
		t.Fatalf("Enabled with DAPR_HTTP_PORT unset")
	}
	s := NewFromEnv()
	if _, err := s.Invoke(context.Background(), "x", http.MethodPost, "p", nil, nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Invoke err = %v, want ErrNotConfigured", err)
	}
	if err := s.Publish(context.Background(), DefaultPubsub, "t", events.Envelope{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Publish err = %v, want ErrNotConfigured", err)
	}
}

func TestConfigFromEnvInvalidPortFailsClosed(t *testing.T) {
	t.Setenv("DAPR_HTTP_PORT", "not-a-port")
	t.Setenv("DAPR_TIMEOUT_MS", "-5")
	cfg := ConfigFromEnv()
	if cfg.Enabled() {
		t.Fatalf("Enabled on malformed port — must fail closed")
	}
	if cfg.Timeout != 0 {
		t.Fatalf("Timeout = %v, want zero (default kept)", cfg.Timeout)
	}
}

func TestConfigFromEnvEnabled(t *testing.T) {
	t.Setenv("DAPR_HTTP_PORT", "3500")
	t.Setenv("DAPR_APP_ID", "member-svc")
	t.Setenv("DAPR_TIMEOUT_MS", "750")
	cfg := ConfigFromEnv()
	if !cfg.Enabled() || cfg.HTTPPort != 3500 || cfg.AppID != "member-svc" {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.timeout() != 750*time.Millisecond {
		t.Fatalf("timeout = %v", cfg.timeout())
	}
}

func TestInvokeSuccess(t *testing.T) {
	var gotPath, gotTenant, gotAuth, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTenant = r.Header.Get("X-Tenant-ID")
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	c := clientFor(t, ts)
	hdr := http.Header{"X-Tenant-ID": {"demo"}, "Authorization": {"Bearer tok"}}
	out, err := c.Invoke(context.Background(), "notification", http.MethodPost,
		"v1/notifications/send", hdr, []byte(`{"template_id":"x"}`))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if string(out) != `{"ok":true}` {
		t.Fatalf("body = %s", out)
	}
	want := "/v1.0/invoke/notification/method/v1/notifications/send"
	if gotPath != want {
		t.Fatalf("path = %s, want %s", gotPath, want)
	}
	if gotTenant != "demo" || gotAuth != "Bearer tok" {
		t.Fatalf("headers not forwarded: tenant=%q auth=%q", gotTenant, gotAuth)
	}
	if !strings.Contains(gotBody, "template_id") {
		t.Fatalf("body = %s", gotBody)
	}
}

func TestInvokeNon2xxIsAuthoritativeHTTPError(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, `{"code":"SEND_FAILED"}`, http.StatusUnprocessableEntity)
	}))
	defer ts.Close()
	c := clientFor(t, ts)
	_, err := c.Invoke(context.Background(), "notification", http.MethodPost, "v1/notifications/send", nil, []byte(`{}`))
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("err = %v (%T), want *HTTPError", err, err)
	}
	if he.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", he.Status)
	}
	if calls != 1 {
		t.Fatalf("calls = %d — HTTP errors must never retry/fallback", calls)
	}
}

func TestInvokeConnRefusedRetriesThenFails(t *testing.T) {
	// Reserve a port and close it: connects are refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	c := NewClient(Config{HTTPPort: port, Timeout: time.Second})
	start := time.Now()
	_, err = c.Invoke(context.Background(), "notification", http.MethodPost, "v1/x", nil, nil)
	if err == nil {
		t.Fatal("Invoke succeeded against a refused port")
	}
	if errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v — transport errors must surface for fallback", err)
	}
	// One bounded retry (retryBackoff) plus two refused dials; the client
	// timeout (1s) must bound the whole attempt so a wedged sidecar never
	// hangs the request path.
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Invoke took %s — timeout backstop broken", time.Since(start))
	}
}

func TestPublishSendsStructuredCloudEvent(t *testing.T) {
	var gotCT, gotPath string
	var ce CloudEvent
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCT = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &ce)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	c := clientFor(t, ts)
	e := events.New(events.TopicClaimDecided, "demo", "clm-1", "benefit",
		map[string]any{"claim_id": "clm-1", "state": "APPROVED"})
	if err := c.Publish(context.Background(), DefaultPubsub, e.Topic, e); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	wantPath := "/v1.0/publish/pfaengine-pubsub/claim.decided"
	if gotPath != wantPath {
		t.Fatalf("path = %s, want %s", gotPath, wantPath)
	}
	if gotCT != "application/cloudevents+json" {
		t.Fatalf("content-type = %s", gotCT)
	}
	if ce.SpecVersion != "1.0" || ce.Type != events.TopicClaimDecided ||
		ce.Source != "app-a" || ce.ID != e.ID || ce.DataContentType != "application/json" {
		t.Fatalf("cloudevent = %+v", ce)
	}
	// .data carries the canonical envelope unchanged.
	var env events.Envelope
	if err := json.Unmarshal(ce.Data, &env); err != nil {
		t.Fatalf("decode envelope data: %v", err)
	}
	if env.Topic != e.Topic || env.TenantID != "demo" || env.AggregateID != "clm-1" {
		t.Fatalf("envelope = %+v", env)
	}
}

func TestPublishNon2xxIsError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "pubsub component not found", http.StatusInternalServerError)
	}))
	defer ts.Close()
	c := clientFor(t, ts)
	err := c.Publish(context.Background(), DefaultPubsub, "t",
		events.New("t", "demo", "a", "test", nil))
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusInternalServerError {
		t.Fatalf("err = %v, want *HTTPError 500", err)
	}
}

func TestBusAdapterFailSoft(t *testing.T) {
	// NoopClient (sidecar not configured): publish is silently skipped.
	NewBusAdapter(NoopClient{}, "").Publish(events.New("t", "demo", "a", "test", nil))

	// Failing sidecar: logged and swallowed, never panics.
	bad := NewClient(Config{HTTPPort: 1, Timeout: 50 * time.Millisecond})
	NewBusAdapter(bad, DefaultPubsub).Publish(events.New("t", "demo", "a", "test", nil))
}

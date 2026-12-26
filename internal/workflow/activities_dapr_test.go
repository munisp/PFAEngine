package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/dapr"
)

// notify through the Dapr sidecar: success path never touches the
// direct URL, and tenant headers ride through the sidecar.
func TestNotifyViaDaprSidecar(t *testing.T) {
	var gotTenant, gotPath string
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTenant = r.Header.Get("X-Tenant-ID")
		_, _ = w.Write([]byte(`{"id":"dlv-1"}`))
	}))
	defer sidecar.Close()

	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("direct path must not be used when the sidecar answers 2xx")
	}))
	defer direct.Close()

	a := Activities{
		NotifyBaseURL: direct.URL,
		Dapr:          dapr.NewClient(dapr.Config{HTTPPort: portOf(t, sidecar), AppID: "worker", Timeout: 2 * time.Second}),
		NotifyAppID:   "notification",
	}
	if err := a.notify(context.Background(), "demo", "member-notification", "+2348000000000", map[string]string{"ref": "r1"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if gotPath != "/v1.0/invoke/notification/method/v1/notifications/send" {
		t.Fatalf("sidecar path = %s", gotPath)
	}
	if gotTenant != "demo" {
		t.Fatalf("tenant header = %q", gotTenant)
	}
}

// Sidecar down (connection refused): the direct HTTP fallback must still
// deliver — notifications never block the workflow money path.
func TestNotifyFallsBackToDirectWhenSidecarDown(t *testing.T) {
	var directBody map[string]any
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&directBody)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "dlv-9"})
	}))
	defer direct.Close()

	a := Activities{
		NotifyBaseURL: direct.URL,
		Dapr:          dapr.NewClient(dapr.Config{HTTPPort: 1, AppID: "worker", Timeout: time.Second}),
		NotifyAppID:   "notification",
	}
	if err := a.notify(context.Background(), "demo", "member-notification", "+2348000000000", map[string]string{"ref": "r1"}); err != nil {
		t.Fatalf("notify fallback: %v", err)
	}
	if directBody["template_id"] != "member-notification" {
		t.Fatalf("direct body = %v", directBody)
	}
}

// Dapr unset (nil): the direct path is primary — the pre-Wave-24
// behaviour is unchanged.
func TestNotifyDirectWhenDaprUnset(t *testing.T) {
	calls := 0
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "dlv-1"})
	}))
	defer direct.Close()
	a := Activities{NotifyBaseURL: direct.URL}
	if err := a.notify(context.Background(), "demo", "member-notification", "to", nil); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if calls != 1 {
		t.Fatalf("direct calls = %d", calls)
	}
}

// A non-2xx answer THROUGH the sidecar is the app's authoritative answer:
// no fallback duplicate, and 4xx classifies non-retryable like direct.
func TestNotifySidecar4xxIsAuthoritative(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"SEND_FAILED"}`, http.StatusUnprocessableEntity)
	}))
	defer sidecar.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("authoritative sidecar answer must not fall back to direct")
	}))
	defer direct.Close()

	a := Activities{
		NotifyBaseURL: direct.URL,
		Dapr:          dapr.NewClient(dapr.Config{HTTPPort: portOf(t, sidecar), AppID: "worker", Timeout: 2 * time.Second}),
		NotifyAppID:   "notification",
	}
	err := a.notify(context.Background(), "demo", "member-notification", "to", nil)
	if err == nil {
		t.Fatal("expected error")
	}
}

func portOf(t *testing.T, ts *httptest.Server) int {
	t.Helper()
	p, err := strconv.Atoi(ts.URL[strings.LastIndex(ts.URL, ":")+1:])
	if err != nil {
		t.Fatalf("parse port from %s: %v", ts.URL, err)
	}
	return p
}

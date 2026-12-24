package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.temporal.io/sdk/temporal"
)

// Stub mode: empty MemberBaseURL keeps the structured-log no-op (testsuite
// and local dev without services).
func TestInitiateFCYReturnStub(t *testing.T) {
	a := Activities{}
	if err := a.InitiateFCYReturn(context.Background(), "t1", "fcy-1", 250000); err != nil {
		t.Fatal(err)
	}
}

// Happy path: the member-svc FCY return surface accepts the initiation.
func TestInitiateFCYReturnHappy(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/fcy/returns" {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			if r.Header.Get("X-Tenant-ID") != "t1" {
				t.Errorf("tenant header missing")
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"return": map[string]any{"ref": "fcy-1", "state": "INITIATED"}})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	a := Activities{MemberBaseURL: srv.URL}
	if err := a.InitiateFCYReturn(context.Background(), "t1", "fcy-1", 250000); err != nil {
		t.Fatal(err)
	}
	if gotBody["ref"] != "fcy-1" || gotBody["amount_cents"] != 250000.0 {
		t.Fatalf("request body: %v", gotBody)
	}
}

// Money-step fail-closed: a 4xx rejection whose read-back shows NO prior
// return surfaces as a non-retryable application error (never swallowed).
func TestInitiateFCYReturnFailClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/fcy/returns":
			http.Error(w, `{"code":"BAD_REQUEST"}`, http.StatusUnprocessableEntity)
		case "/api/v1/fcy/returns/fcy-2":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := Activities{MemberBaseURL: srv.URL}
	err := a.InitiateFCYReturn(context.Background(), "t1", "fcy-2", 99000)
	if err == nil || !temporal.IsApplicationError(err) {
		t.Fatalf("rejection must surface as non-retryable, got %v", err)
	}
}

// Idempotent replay: a duplicate initiation (409 FCY_RETURN_EXISTS) is
// exactly-once-safe when the read-back shows the return already INITIATED.
func TestInitiateFCYReturnIdempotentReplay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/fcy/returns":
			http.Error(w, `{"code":"FCY_RETURN_EXISTS"}`, http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/fcy/returns/fcy-3":
			_ = json.NewEncoder(w).Encode(map[string]string{"ref": "fcy-3", "state": "INITIATED"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := Activities{MemberBaseURL: srv.URL}
	if err := a.InitiateFCYReturn(context.Background(), "t1", "fcy-3", 250000); err != nil {
		t.Fatalf("duplicate with completed prior attempt must succeed: %v", err)
	}
}

// 5xx from the FCY surface is retryable (Temporal backoff applies).
func TestInitiateFCYReturn5xxRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()
	a := Activities{MemberBaseURL: srv.URL}
	err := a.InitiateFCYReturn(context.Background(), "t1", "fcy-4", 100)
	if err == nil || temporal.IsApplicationError(err) {
		t.Fatalf("5xx must be a retryable error, got %T: %v", err, err)
	}
}

package pencomrails

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// photoRail stubs the assumed PenCas photo-validation endpoint.
type photoRail struct {
	srv      *httptest.Server
	lastPIN  string
	lastBody string
	handler  func(w http.ResponseWriter, r *http.Request)
}

func newPhotoRail(t *testing.T, apiKey string) *photoRail {
	t.Helper()
	rail := &photoRail{}
	rail.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		rail.lastBody = string(body)
		var in photoValidationRequest
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		rail.lastPIN = in.PIN
		if rail.handler != nil {
			rail.handler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"verdict_id":"PV-2026-0001","score":0.93,"matched":true}`)
	}))
	t.Cleanup(rail.srv.Close)
	return rail
}

func TestPenCasPhotoValidateMatch(t *testing.T) {
	rail := newPhotoRail(t, "k1")
	c := &PenCasClient{BaseURL: rail.srv.URL, APIKey: "k1", PFACode: "PFA001"}
	v := NewPhotoValidator(c)

	score, matched, err := v.ValidatePhoto(context.Background(), "PEN123456789012", "aGVsbG8=")
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !matched || score != 0.93 {
		t.Fatalf("score=%v matched=%v", score, matched)
	}
	if rail.lastPIN != "PEN123456789012" {
		t.Fatalf("pin not carried: %q", rail.lastPIN)
	}
	if !strings.Contains(rail.lastBody, "aGVsbG8=") {
		t.Fatal("photo must be passed straight through")
	}

	// A clean non-match verdict is (score, false, nil) — not an error.
	rail.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"verdict_id":"PV-2026-0002","score":0.11,"matched":false}`)
	}
	score, matched, err = v.ValidatePhoto(context.Background(), "PEN123456789012", "aGVsbG8=")
	if err != nil || matched || score != 0.11 {
		t.Fatalf("non-match: score=%v matched=%v err=%v", score, matched, err)
	}
}

func TestPenCasPhotoValidateFailClosed(t *testing.T) {
	ctx := context.Background()

	// Nil adapter / unconfigured client: hard error, never a pass.
	var nilAdapter *PhotoValidator
	if _, matched, err := nilAdapter.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("nil adapter must fail closed")
	}
	if _, matched, err := NewPhotoValidator(nil).ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("nil client must fail closed")
	}
	if _, matched, err := NewPhotoValidator(&PenCasClient{}).ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("unconfigured client must fail closed")
	}

	rail := newPhotoRail(t, "k1")
	v := NewPhotoValidator(&PenCasClient{BaseURL: rail.srv.URL, APIKey: "k1"})

	// Empty inputs are rejected client-side before any HTTP call.
	if _, _, err := v.ValidatePhoto(ctx, "", "aGVsbG8="); err == nil {
		t.Fatal("empty RSA id must be rejected")
	}
	if _, _, err := v.ValidatePhoto(ctx, "PEN123456789012", ""); err == nil {
		t.Fatal("empty photo must be rejected")
	}

	// 401 from the rail (wrong key): hard error.
	bad := NewPhotoValidator(&PenCasClient{BaseURL: rail.srv.URL, APIKey: "WRONG"})
	if _, matched, err := bad.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("401 from rail must fail closed")
	}

	// 5xx from the rail: hard error.
	rail.handler = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}
	if _, matched, err := v.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("500 from rail must fail closed")
	}

	// Malformed JSON: hard error.
	rail.handler = func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{not json`)
	}
	if _, matched, err := v.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("malformed reply must fail closed")
	}

	// Incomplete verdict (missing matched): hard error — never a zero-value
	// pass/fail guess.
	rail.handler = func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"verdict_id":"PV-1","score":0.9}`)
	}
	if _, matched, err := v.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("missing matched field must fail closed")
	}

	// Out-of-range score: hard error.
	rail.handler = func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"verdict_id":"PV-1","score":1.7,"matched":true}`)
	}
	if _, matched, err := v.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("out-of-range score must fail closed")
	}

	// Transport error (dead server): hard error.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead.Close()
	down := NewPhotoValidator(&PenCasClient{BaseURL: dead.URL, APIKey: "k1", HTTP: dead.Client()})
	if _, matched, err := down.ValidatePhoto(ctx, "PEN123456789012", "aGVsbG8="); err == nil || matched {
		t.Fatal("transport error must fail closed")
	}
}

// TestPhotoValidatorNeverLogsPhoto guards the privacy rule: the photo
// payload must never appear in error strings.
func TestPhotoValidatorNeverLogsPhoto(t *testing.T) {
	rail := newPhotoRail(t, "k1")
	rail.handler = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream exploded", http.StatusBadGateway)
	}
	v := NewPhotoValidator(&PenCasClient{BaseURL: rail.srv.URL, APIKey: "k1"})
	const photo = "U0VMSUQtUEhPVE8tMTIzNA=="
	_, _, err := v.ValidatePhoto(context.Background(), "PEN123456789012", photo)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), photo) {
		t.Fatalf("photo leaked into error: %v", err)
	}
}

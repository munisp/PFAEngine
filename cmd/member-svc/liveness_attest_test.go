package main

// Wave 30 (Track C): device-attestation HTTP surface tests. Hermetic —
// the Play Integrity verifier points at an httptest JWKS server that 500s,
// so presented tokens fail closed ("failed" verdict). Covers the policy
// mapping on /api/v1/liveness/verify: 403 ATTESTATION_REQUIRED, 403
// ATTESTATION_FAILED, 503 ATTESTATION_UNCONFIGURED, plus report-mode
// risk-flagging on the eKYC challenge respond route. No new routes were
// added — only the optional `attestation` request field on the existing
// verify/respond endpoints.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/docupload"
	"github.com/munisp/pfaengine/internal/liveness"
)

// withAttestation wires liveness + pairing + an attestation verifier in
// the given mode. jwksURL is only used when playConfigured is true.
func withAttestation(t *testing.T, d *deps, mode liveness.AttestMode, playConfigured bool, jwksURL string) {
	t.Helper()
	withPairing(t, d)
	cfg := liveness.AttestConfig{Mode: mode, Skew: time.Minute}
	if playConfigured {
		cfg.PlayPackage = "com.example.pfa"
		cfg.PlayJWKSURL = jwksURL
	}
	d.liveness.SetAttestation(liveness.NewAttestVerifier(cfg))
}

func deadJWKS(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// issuePairedChallenge issues an action-bound challenge and returns id+nonce.
func issuePairedChallenge(t *testing.T, h http.Handler) (string, string, []liveness.Action) {
	t.Helper()
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/challenges", "t1", "member",
		fmt.Sprintf(`{"session_id":"sess-%d","action_type":"withdrawal","action_ref":"micropension:rsa-1"}`,
			time.Now().UnixNano()))
	if rr.Code != http.StatusCreated {
		t.Fatalf("issue = %d: %s", rr.Code, rr.Body.String())
	}
	var ch struct {
		ID      string            `json:"id"`
		Nonce   string            `json:"nonce"`
		Actions []liveness.Action `json:"actions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ch); err != nil {
		t.Fatal(err)
	}
	return ch.ID, ch.Nonce, ch.Actions
}

func passBody(challengeID, nonce string, actions []liveness.Action, attestation string) string {
	results := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		results = append(results, map[string]any{"action": a, "passed": true, "score": 0.9})
	}
	body, _ := json.Marshal(map[string]any{
		"challenge_id": challengeID, "nonce": nonce, "results": results,
		"attestation": json.RawMessage(attestation),
	})
	return string(body)
}

func TestAttestationRequireModeMissingToken403(t *testing.T) {
	d := newTestDeps()
	withAttestation(t, d, liveness.AttestRequire, true, deadJWKS(t).URL)
	h := d.handler()
	id, nonce, actions := issuePairedChallenge(t, h)
	// No attestation field at all -> 403 ATTESTATION_REQUIRED.
	results := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		results = append(results, map[string]any{"action": a, "passed": true, "score": 0.9})
	}
	body, _ := json.Marshal(map[string]any{"challenge_id": id, "nonce": nonce, "results": results})
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", "t1", "member", string(body))
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "ATTESTATION_REQUIRED") {
		t.Fatalf("expected 403 ATTESTATION_REQUIRED, got %d %s", rr.Code, rr.Body.String())
	}
	// Audit must carry the coarse rejection — never token material.
	found := false
	for _, ev := range d.audit.Events() {
		if ev.Action == "liveness.attestation.rejected" {
			found = true
			if strings.Contains(fmt.Sprintf("%v", ev.After), "a.b.c") {
				t.Fatal("audit must never carry raw attestation material")
			}
		}
	}
	if !found {
		t.Fatal("expected liveness.attestation.rejected audit event")
	}
}

func TestAttestationRequireModeFailedToken403(t *testing.T) {
	d := newTestDeps()
	withAttestation(t, d, liveness.AttestRequire, true, deadJWKS(t).URL)
	h := d.handler()
	id, nonce, actions := issuePairedChallenge(t, h)
	att := `{"provider":"play_integrity","token":"a.b.c"}`
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", "t1", "member",
		passBody(id, nonce, actions, att))
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "ATTESTATION_FAILED") {
		t.Fatalf("expected 403 ATTESTATION_FAILED, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestAttestationRequireModeUnconfigured503(t *testing.T) {
	d := newTestDeps()
	// Require mode with NO provider configured -> fail closed 503.
	withAttestation(t, d, liveness.AttestRequire, false, "")
	h := d.handler()
	id, nonce, actions := issuePairedChallenge(t, h)
	att := `{"provider":"play_integrity","token":"a.b.c"}`
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", "t1", "member",
		passBody(id, nonce, actions, att))
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "ATTESTATION_UNCONFIGURED") {
		t.Fatalf("expected 503 ATTESTATION_UNCONFIGURED, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestAttestationReportModeEKYCFlag(t *testing.T) {
	d := newTestDeps()
	withAttestation(t, d, liveness.AttestReport, true, deadJWKS(t).URL)
	d.ekyc.SetLiveness(d.liveness)
	// Drive a session to IDENTITY_CHECK (same pattern as withLiveness).
	s := d.ekyc.Start("t1", "m-att-1", "tester")
	var err error
	if s, err = d.ekyc.SubmitDocument("t1", s.ID, docupload.DocNINSlip, "r1", "", false, "tester"); err != nil {
		t.Fatal(err)
	}
	if s, err = d.ekyc.VerifyIdentity("t1", s.ID, "", "", "", "", "", "tester"); err != nil {
		t.Fatal(err)
	}
	// Issue the challenge through the handler.
	w := httptest.NewRecorder()
	d.ekycIssueChallenge(w, reqWithID(http.MethodPost, "/api/v1/ekyc/sessions/"+s.ID+"/challenge", s.ID, ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("challenge = %d: %s", w.Code, w.Body.String())
	}
	var ch struct {
		ID      string            `json:"id"`
		Nonce   string            `json:"nonce"`
		Actions []liveness.Action `json:"actions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ch); err != nil {
		t.Fatal(err)
	}
	// Respond with a failing attestation: report mode must NOT block, but
	// the session carries the attestation_failed risk flag.
	att := `{"provider":"play_integrity","token":"a.b.c"}`
	w = httptest.NewRecorder()
	d.ekycRespondChallenge(w, reqWithID(http.MethodPost,
		"/api/v1/ekyc/sessions/"+s.ID+"/challenge/respond", s.ID,
		passBody(ch.ID, ch.Nonce, ch.Actions, att)))
	if w.Code != http.StatusOK {
		t.Fatalf("report mode must not block: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "attestation_failed") {
		t.Fatalf("expected attestation_failed risk flag on session, got %s", w.Body.String())
	}
}

// TestAttestationOffZeroChange: with the seam off (default), an
// attestation field on the request is ignored entirely — the existing
// pairing flow is byte-compatible.
func TestAttestationOffZeroChange(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	h := d.handler()
	id, nonce, actions := issuePairedChallenge(t, h)
	att := `{"provider":"play_integrity","token":"a.b.c"}`
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", "t1", "member",
		passBody(id, nonce, actions, att))
	if rr.Code != http.StatusOK {
		t.Fatalf("off mode must not interfere: %d %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "pairing_ticket") {
		t.Fatalf("expected pairing ticket, got %s", rr.Body.String())
	}
}

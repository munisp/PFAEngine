// attest_test.go — Wave 30 (Track C): device-attestation policy on the
// eKYC challenge-response path. Hermetic: the Play Integrity verifier is
// pointed at a dead JWKS endpoint so presented tokens fail verification
// (key fetch fails closed → coarse "failed" verdict), which is all the
// report-mode risk-flag path needs.
package ekyc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/liveness"
)

// attestEngine returns an ekyc engine whose liveness engine carries an
// attestation verifier in the given mode. The JWKS endpoint 500s, so any
// presented Play Integrity token fails closed ("failed" verdict).
func attestEngine(t *testing.T, mode liveness.AttestMode) (*Engine, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	e, _ := newEngine(goodIntel)
	le := liveness.New(0.60)
	le.SetAttestation(liveness.NewAttestVerifier(liveness.AttestConfig{
		Mode:        mode,
		Skew:        time.Minute,
		PlayPackage: "com.example.pfa",
		PlayJWKSURL: srv.URL,
	}))
	e.SetLiveness(le)
	return e, srv
}

// TestAttestationReportModeFlagsSession: in report mode a FAILED device
// attestation never blocks the challenge verdict, but it adds the
// attestation_failed risk flag (weight 40 → manual review) on the session.
func TestAttestationReportModeFlagsSession(t *testing.T) {
	e, _ := attestEngine(t, liveness.AttestReport)
	s := toIdentityCheck(t, e)
	view, err := e.IssueChallenge("t1", s.ID, "tester")
	if err != nil {
		t.Fatal(err)
	}
	att := &liveness.Attestation{Provider: liveness.AttestProviderPlayIntegrity, Token: "a.b.c"}
	s, err = e.SubmitChallengeResponseAttested(context.Background(), "t1", s.ID, view.ID, view.Nonce,
		passAll(view, 0.90), att, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if !s.ChallengePassed {
		t.Fatalf("report mode must not block the liveness verdict, got %+v", s)
	}
	found := false
	for _, f := range s.RiskFlags {
		if f == "attestation_failed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected attestation_failed flag, got %v", s.RiskFlags)
	}
	if s.RiskScore < 40 {
		t.Fatalf("expected risk score >= 40 from attestation flag, got %d", s.RiskScore)
	}
}

// TestAttestationReportModeCleanTokenUnflagged: report mode with NO
// attestation presented records the absence but does not flag.
func TestAttestationReportModeCleanTokenUnflagged(t *testing.T) {
	e, _ := attestEngine(t, liveness.AttestReport)
	s := toIdentityCheck(t, e)
	view, err := e.IssueChallenge("t1", s.ID, "tester")
	if err != nil {
		t.Fatal(err)
	}
	s, err = e.SubmitChallengeResponseAttested(context.Background(), "t1", s.ID, view.ID, view.Nonce,
		passAll(view, 0.90), nil, "tester")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range s.RiskFlags {
		if f == "attestation_failed" {
			t.Fatalf("absent attestation must not flag in report mode: %v", s.RiskFlags)
		}
	}
}

// TestAttestationRequireModeFailsClosed: require mode fails closed on the
// eKYC respond path (403 ATTESTATION_REQUIRED at the handler) — the
// default scope is paired challenges, so use ATTEST_REQUIRE_ALL semantics
// via a paired-style config. Here the verifier has RequireAll on, which
// gates the (unpaired) eKYC challenge too.
func TestAttestationRequireModeFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	e, _ := newEngine(goodIntel)
	le := liveness.New(0.60)
	le.SetAttestation(liveness.NewAttestVerifier(liveness.AttestConfig{
		Mode: liveness.AttestRequire, Skew: time.Minute, RequireAll: true,
		PlayPackage: "com.example.pfa", PlayJWKSURL: srv.URL,
	}))
	e.SetLiveness(le)
	s := toIdentityCheck(t, e)
	view, err := e.IssueChallenge("t1", s.ID, "tester")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.SubmitChallengeResponseAttested(context.Background(), "t1", s.ID, view.ID, view.Nonce,
		passAll(view, 0.90), nil, "tester")
	if !errors.Is(err, liveness.ErrAttestationRequired) {
		t.Fatalf("expected ErrAttestationRequired, got %v", err)
	}
	// And a failing presented token maps to ErrAttestationFailed.
	s2 := toIdentityCheck(t, e)
	view2, err := e.IssueChallenge("t1", s2.ID, "tester")
	if err != nil {
		t.Fatal(err)
	}
	att := &liveness.Attestation{Provider: liveness.AttestProviderPlayIntegrity, Token: "a.b.c"}
	_, err = e.SubmitChallengeResponseAttested(context.Background(), "t1", s2.ID, view2.ID, view2.Nonce,
		passAll(view2, 0.90), att, "tester")
	if !errors.Is(err, liveness.ErrAttestationFailed) {
		t.Fatalf("expected ErrAttestationFailed, got %v", err)
	}
}

// TestAttestationSeamOffUnchanged: without a verifier the attested submit
// path is byte-compatible with the legacy one.
func TestAttestationSeamOffUnchanged(t *testing.T) {
	e := challengeEngine(t, false)
	s := toIdentityCheck(t, e)
	view, err := e.IssueChallenge("t1", s.ID, "tester")
	if err != nil {
		t.Fatal(err)
	}
	att := &liveness.Attestation{Provider: liveness.AttestProviderPlayIntegrity, Token: "a.b.c"}
	s, err = e.SubmitChallengeResponseAttested(context.Background(), "t1", s.ID, view.ID, view.Nonce,
		passAll(view, 0.90), att, "tester")
	if err != nil || !s.ChallengePassed {
		t.Fatalf("off seam must ignore attestation entirely: %+v err=%v", s, err)
	}
	for _, f := range s.RiskFlags {
		if f == "attestation_failed" {
			t.Fatalf("off seam must not flag: %v", s.RiskFlags)
		}
	}
}

package main

// Wave 20 pairing rollout (benefit-svc): liveness action-pairing on the
// claim MONEY-MOVEMENT routes. instruct-payment and confirm-paid are
// kobo-threshold gated (LIVENESS_REQUIRED_ABOVE_KOBO, default ₦1m); the
// ticket is bound to action_type claim.instruct_payment /
// claim.confirm_paid with action_ref = claim id. Covers the
// challenge->verify->mutation happy path with a real HMAC key, missing /
// expired / reused / wrong-action-ref tickets, the fail-closed unset-key
// path, and the threshold boundary.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/death"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/money"
)

type livenessFixture struct {
	t    *testing.T
	srv  *httptest.Server
	aud  *audit.Store
	gate *livenessGate
}

// newLivenessFixture stands up the full production chain (tenant ->
// dev-mode auth bridge -> mux) with a funded RSA and a pairing gate
// backed by a real HMAC key.
func newLivenessFixture(t *testing.T, gate *livenessGate) *livenessFixture {
	t.Helper()
	lg := ledger.New()
	_ = lg.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = lg.OpenAccount(ledger.Account{ID: benefit.RSAAccount("rsa-1"), TenantID: "t1", Name: "RSA rsa-1", Type: ledger.Liability, Currency: "NGN"})
	if _, err := lg.Post("t1", "contribution 2024-01", "seed", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(100000000)}, // ₦100m
		{AccountID: benefit.RSAAccount("rsa-1"), Credit: money.NGN(100000000)},
	}); err != nil {
		t.Fatal(err)
	}
	svc := benefit.NewService()
	svc.AttachLedger(lg)
	aud := audit.NewStore()
	if gate == nil {
		gate = &livenessGate{
			engine:    liveness.New(0.60),
			pairing:   liveness.NewPairing([]byte("benefit-test-pairing-key"), 0),
			aboveKobo: liveness.DefaultRequiredAboveKobo,
		}
	}
	srv := httptest.NewServer(secure(authn.NewVerifier(testSigningSecret), true,
		newMux(svc, aud, lg, death.NewEngine(), nil, gate)))
	t.Cleanup(srv.Close)
	return &livenessFixture{t: t, srv: srv, aud: aud, gate: gate}
}

func (f *livenessFixture) do(method, path, body string) (int, map[string]any) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, bytes.NewBufferString(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("X-Actor", "maker-1")
	req.Header.Set("X-Actor-Role", "OPS")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// approvedClaim submits + approves a LUMP_SUM claim and returns its id.
func (f *livenessFixture) approvedClaim(amountKobo int64) string {
	f.t.Helper()
	code, out := f.do(http.MethodPost, "/v1/claims",
		fmt.Sprintf(`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":%d,"balance_kobo":10000000000,"age_years":55,"rule_version":"v1"}`, amountKobo))
	if code != http.StatusCreated {
		f.t.Fatalf("submit = %d: %v", code, out)
	}
	id, _ := out["id"].(string)
	if id == "" {
		f.t.Fatalf("submit returned no id: %v", out)
	}
	// Maker-checker: the approver differs from the submitter.
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/claims/"+id+"/decision",
		bytes.NewBufferString(`{"approve":true,"reason":"docs ok"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("X-Actor", "checker-1")
	req.Header.Set("X-Actor-Role", "OPS")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		f.t.Fatalf("decision = %d", res.StatusCode)
	}
	return id
}

// pairingTicket runs the full challenge->verify route flow for an action
// tuple and returns the minted ticket.
func (f *livenessFixture) pairingTicket(actionType, actionRef string) string {
	f.t.Helper()
	code, out := f.do(http.MethodPost, "/v1/claims/liveness/challenges",
		fmt.Sprintf(`{"session_id":"sess-%d","action_type":%q,"action_ref":%q}`,
			time.Now().UnixNano(), actionType, actionRef))
	if code != http.StatusCreated {
		f.t.Fatalf("issue challenge = %d: %v", code, out)
	}
	id, _ := out["id"].(string)
	nonce, _ := out["nonce"].(string)
	actions, _ := out["actions"].([]any)
	if id == "" || nonce == "" || len(actions) < 2 {
		f.t.Fatalf("bad bound challenge: %v", out)
	}
	results := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		results = append(results, map[string]any{"action": a, "passed": true, "score": 0.9})
	}
	body, _ := json.Marshal(map[string]any{"challenge_id": id, "nonce": nonce, "results": results})
	code, out = f.do(http.MethodPost, "/v1/claims/liveness/verify", string(body))
	if code != http.StatusOK {
		f.t.Fatalf("verify = %d: %v", code, out)
	}
	ticket, _ := out["pairing_ticket"].(string)
	if !strings.HasPrefix(ticket, "plt1.") {
		f.t.Fatalf("expected plt1 ticket, got %v", out)
	}
	return ticket
}

func TestClaimPayoutPairingHappyPath(t *testing.T) {
	f := newLivenessFixture(t, nil)
	claimID := f.approvedClaim(150000000) // ₦1.5m > ₦1m threshold

	// Missing ticket -> 403 LIVENESS_PAIRING_REQUIRED.
	code, out := f.do(http.MethodPost, "/v1/claims/"+claimID+"/instruct-payment", `{}`)
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("unpaired instruct = %d: %v", code, out)
	}

	// Ticket bound to a DIFFERENT claim (action_ref mismatch) -> 403,
	// and the probe must NOT burn the legitimate ticket.
	wrong := f.pairingTicket(liveness.ActionTypeClaimInstructPayment, "clm-other")
	code, out = f.do(http.MethodPost, "/v1/claims/"+claimID+"/instruct-payment",
		fmt.Sprintf(`{"liveness_ticket":%q}`, wrong))
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("wrong-action instruct = %d: %v", code, out)
	}

	// Ticket bound to THIS claim's instruction -> 200.
	ticket := f.pairingTicket(liveness.ActionTypeClaimInstructPayment, claimID)
	code, out = f.do(http.MethodPost, "/v1/claims/"+claimID+"/instruct-payment",
		fmt.Sprintf(`{"custodian_ref":"CUST-1","liveness_ticket":%q}`, ticket))
	if code != http.StatusOK {
		t.Fatalf("paired instruct = %d: %v", code, out)
	}

	// Replay of the consumed ticket -> 403 (single-use).
	code, out = f.do(http.MethodPost, "/v1/claims/"+claimID+"/instruct-payment",
		fmt.Sprintf(`{"liveness_ticket":%q}`, ticket))
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("replayed instruct = %d: %v", code, out)
	}

	// confirm-paid is separately bound: the instruction ticket does not
	// unlock it (wrong action_type), a confirm-paid ticket does.
	code, out = f.do(http.MethodPost, "/v1/claims/"+claimID+"/confirm-paid",
		`{"payment_ref":"PAY-1"}`)
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("unpaired confirm = %d: %v", code, out)
	}
	confirmTicket := f.pairingTicket(liveness.ActionTypeClaimConfirmPaid, claimID)
	code, out = f.do(http.MethodPost, "/v1/claims/"+claimID+"/confirm-paid",
		fmt.Sprintf(`{"payment_ref":"PAY-1","liveness_ticket":%q}`, confirmTicket))
	if code != http.StatusOK {
		t.Fatalf("paired confirm = %d: %v", code, out)
	}

	// Audit: verified + rejected events, never the ticket material.
	var sawVerified, sawRejected bool
	for _, ev := range f.aud.Events() {
		sawVerified = sawVerified || ev.Action == "liveness.pairing.verified"
		sawRejected = sawRejected || ev.Action == "liveness.pairing.rejected"
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), ticket) || strings.Contains(string(b), confirmTicket) {
			t.Fatal("pairing ticket material leaked into the audit chain")
		}
	}
	if !sawVerified || !sawRejected {
		t.Fatal("expected liveness.pairing.verified and liveness.pairing.rejected audit events")
	}
}

func TestClaimPayoutPairingThresholdBoundary(t *testing.T) {
	f := newLivenessFixture(t, nil)

	// ₦1 BELOW the threshold: no pairing required.
	below := f.approvedClaim(liveness.DefaultRequiredAboveKobo - 1)
	code, out := f.do(http.MethodPost, "/v1/claims/"+below+"/instruct-payment", `{}`)
	if code != http.StatusOK {
		t.Fatalf("₦1 below threshold must not require pairing, got %d: %v", code, out)
	}

	// Exactly AT the threshold: pairing required.
	at := f.approvedClaim(liveness.DefaultRequiredAboveKobo)
	code, out = f.do(http.MethodPost, "/v1/claims/"+at+"/instruct-payment", `{}`)
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("threshold instruct = %d: %v", code, out)
	}
	code, out = f.do(http.MethodPost, "/v1/claims/"+below+"/confirm-paid", `{"payment_ref":"PAY-B"}`)
	if code != http.StatusOK {
		t.Fatalf("below-threshold confirm must not require pairing, got %d: %v", code, out)
	}
}

func TestClaimPayoutPairingExpiredTicket(t *testing.T) {
	f := newLivenessFixture(t, nil)
	claimID := f.approvedClaim(150000000)
	ticket := f.pairingTicket(liveness.ActionTypeClaimInstructPayment, claimID)

	// Advance the pairing clock past the ticket TTL (default 120s).
	f.gate.pairing.SetClock(func() time.Time { return time.Now().UTC().Add(121 * time.Second) })
	code, out := f.do(http.MethodPost, "/v1/claims/"+claimID+"/instruct-payment",
		fmt.Sprintf(`{"liveness_ticket":%q}`, ticket))
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("expired ticket = %d: %v", code, out)
	}
}

func TestClaimPayoutPairingUnsetKeyFailsClosed(t *testing.T) {
	f := newLivenessFixture(t, &livenessGate{
		engine:    liveness.New(0.60),
		pairing:   liveness.NewPairing(nil, 0), // LIVENESS_PAIRING_KEY unset
		aboveKobo: liveness.DefaultRequiredAboveKobo,
	})
	claimID := f.approvedClaim(150000000)

	// Enforcement at the action gate fails closed (503, never a pass).
	code, out := f.do(http.MethodPost, "/v1/claims/"+claimID+"/instruct-payment",
		`{"liveness_ticket":"plt1.x.0.y"}`)
	if code != http.StatusServiceUnavailable || out["code"] != "LIVENESS_PAIRING_UNCONFIGURED" {
		t.Fatalf("unset-key instruct = %d: %v", code, out)
	}

	// Completing a bound challenge fails closed at ticket minting (503).
	code, out = f.do(http.MethodPost, "/v1/claims/liveness/challenges",
		`{"session_id":"sess-k","action_type":"claim.instruct_payment","action_ref":"clm-x"}`)
	if code != http.StatusCreated {
		t.Fatalf("issue = %d: %v", code, out)
	}
	id, _ := out["id"].(string)
	nonce, _ := out["nonce"].(string)
	actions, _ := out["actions"].([]any)
	results := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		results = append(results, map[string]any{"action": a, "passed": true, "score": 0.9})
	}
	body, _ := json.Marshal(map[string]any{"challenge_id": id, "nonce": nonce, "results": results})
	code, out = f.do(http.MethodPost, "/v1/claims/liveness/verify", string(body))
	if code != http.StatusServiceUnavailable || out["code"] != "LIVENESS_PAIRING_UNCONFIGURED" {
		t.Fatalf("unset-key verify = %d: %v", code, out)
	}
}

// TestClaimLivenessChallengeRoutesStaffOnly: the benefit challenge/verify
// routes are staff-gated like the payout routes they unlock.
func TestClaimLivenessChallengeRoutesStaffOnly(t *testing.T) {
	f := newLivenessFixture(t, nil)
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/claims/liveness/challenges",
		bytes.NewBufferString(`{"session_id":"s","action_type":"claim.instruct_payment","action_ref":"clm-x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("X-Actor", "member-1") // no staff role
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("member challenge issue = %d, want 403", res.StatusCode)
	}
}

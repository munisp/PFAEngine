package main

// Wave 20 (Track B): liveness action-pairing tests. Covers the
// /api/v1/liveness/challenges + /api/v1/liveness/verify routes end-to-end,
// the micropension withdrawal threshold gate (₦1 below = free, ₦1m =
// paired), wrong-action rejection, ticket replay, the fail-closed unset-key
// path, and the require_liveness e-sign ceremony.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/esign"
	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
)

// withPairing wires the liveness engine + pairing into test deps.
func withPairing(t *testing.T, d *deps) {
	t.Helper()
	d.liveness = liveness.New(0.60)
	d.livenessPairing = liveness.NewPairing([]byte("test-pairing-key"), 0)
}

// pairingTicket runs the full issue->verify route flow for an action tuple
// and returns the minted ticket.
func pairingTicket(t *testing.T, h http.Handler, tenant, actor, role, actionType, actionRef string) string {
	t.Helper()
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/challenges", tenant, role,
		fmt.Sprintf(`{"session_id":"sess-%d","action_type":%q,"action_ref":%q}`,
			time.Now().UnixNano(), actionType, actionRef))
	if rr.Code != http.StatusCreated {
		t.Fatalf("issue challenge = %d: %s", rr.Code, rr.Body.String())
	}
	var ch struct {
		ID      string            `json:"id"`
		Nonce   string            `json:"nonce"`
		Actions []liveness.Action `json:"actions"`
		Binding string            `json:"binding_hash"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ch); err != nil {
		t.Fatal(err)
	}
	if ch.ID == "" || ch.Nonce == "" || len(ch.Actions) < 2 || ch.Binding == "" {
		t.Fatalf("bad bound challenge: %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `"used"`) {
		t.Fatal("internal field 'used' must not leak in the challenge view")
	}
	results := make([]map[string]any, 0, len(ch.Actions))
	for _, a := range ch.Actions {
		results = append(results, map[string]any{"action": a, "passed": true, "score": 0.9})
	}
	body, _ := json.Marshal(map[string]any{"challenge_id": ch.ID, "nonce": ch.Nonce, "results": results})
	rr = doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", tenant, role, string(body))
	if rr.Code != http.StatusOK {
		t.Fatalf("verify challenge = %d: %s", rr.Code, rr.Body.String())
	}
	var out struct {
		Verdict struct {
			Passed bool `json:"passed"`
		} `json:"verdict"`
		Ticket string `json:"pairing_ticket"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Verdict.Passed || !strings.HasPrefix(out.Ticket, "plt1.") {
		t.Fatalf("expected passed verdict + ticket, got %s", rr.Body.String())
	}
	return out.Ticket
}

// fundedMicro opens a seasoned, funded PPP account for a fresh person.
func fundedMicro(t *testing.T, d *deps, tenant string, ngn int64) string {
	t.Helper()
	p := d.members.CreatePerson(tenant, "PPP Saver", "1990-01-01", "", "")
	past := time.Now().UTC().AddDate(0, -4, 0)
	acct := micropension.Open(past)
	acct.OwnerID = p.ID
	acct.Contribute(money.NGN(ngn), past)
	d.micro[p.ID] = acct
	return p.ID
}

func auditActions(d *deps) []string {
	out := []string{}
	for _, ev := range d.audit.Events() {
		out = append(out, ev.Action)
	}
	return out
}

func TestLivenessPairingWithdrawalFlow(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-wd-%d", time.Now().UnixNano())
	pid := fundedMicro(t, d, tenant, 4000000) // ₦4m -> ₦2m contingent

	// Above threshold (₦2m) without a ticket -> 403 LIVENESS_PAIRING_REQUIRED.
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":200000000}`)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// Mint a ticket bound to THIS withdrawal action and retry -> 201.
	ticket := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeWithdrawal, "micropension:"+pid)
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":200000000,"liveness_ticket":`+fmt.Sprintf("%q", ticket)+`}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("paired withdrawal = %d: %s", rr.Code, rr.Body.String())
	}

	// Replay of the consumed ticket -> 403 (single-use).
	pid2 := fundedMicro(t, d, tenant, 4000000)
	_ = pid2
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":200000000,"liveness_ticket":`+fmt.Sprintf("%q", ticket)+`}`)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// Audit: verified + rejected entries, never the ticket material.
	actions := auditActions(d)
	var sawVerified, sawRejected bool
	for _, a := range actions {
		sawVerified = sawVerified || a == "liveness.pairing.verified"
		sawRejected = sawRejected || a == "liveness.pairing.rejected"
	}
	if !sawVerified || !sawRejected {
		t.Fatalf("expected pairing verified+rejected audits, got %v", actions)
	}
	for _, ev := range d.audit.Events() {
		if strings.Contains(string(ev.After), ticket) {
			t.Fatal("pairing ticket material leaked into the audit chain")
		}
	}
}

func TestLivenessPairingThresholdBoundary(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-thr-%d", time.Now().UnixNano())

	// ₦1 BELOW the ₦1m threshold: no pairing required.
	pid := fundedMicro(t, d, tenant, 4000000)
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":99999999}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("₦1 below threshold must not require pairing, got %d: %s", rr.Code, rr.Body.String())
	}

	// Exactly ₦1m: pairing required.
	pid2 := fundedMicro(t, d, tenant, 4000000)
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/"+pid2+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100000000}`)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")
}

func TestLivenessPairingWrongActionRejected(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-xact-%d", time.Now().UnixNano())
	pid := fundedMicro(t, d, tenant, 4000000)
	other := fundedMicro(t, d, tenant, 4000000)

	// Ticket minted for a DIFFERENT member's withdrawal.
	ticket := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeWithdrawal, "micropension:"+other)
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100000000,"liveness_ticket":`+fmt.Sprintf("%q", ticket)+`}`)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")
}

func TestLivenessPairingUnsetKeyFailsClosed(t *testing.T) {
	d := newTestDeps()
	d.liveness = liveness.New(0.60)
	d.livenessPairing = liveness.NewPairing(nil, 0) // LIVENESS_PAIRING_KEY unset
	h := d.handler()
	tenant := fmt.Sprintf("pair-nokey-%d", time.Now().UnixNano())

	// Completing a bound challenge fails closed at ticket minting (503).
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/challenges", tenant, "STAFF",
		`{"session_id":"sess-k","action_type":"withdrawal","action_ref":"micropension:x"}`)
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
	results := make([]map[string]any, 0, len(ch.Actions))
	for _, a := range ch.Actions {
		results = append(results, map[string]any{"action": a, "passed": true, "score": 0.9})
	}
	body, _ := json.Marshal(map[string]any{"challenge_id": ch.ID, "nonce": ch.Nonce, "results": results})
	rr = doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", tenant, "STAFF", string(body))
	assertCode(t, rr, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED")

	// And enforcement at the action gate fails closed too (503, not a pass).
	pid := fundedMicro(t, d, tenant, 4000000)
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100000000,"liveness_ticket":"plt1.x.0.y"}`)
	assertCode(t, rr, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED")
}

func TestLivenessPairingESignCeremony(t *testing.T) {
	d, snd := esignRouteDeps(t)
	withPairing(t, d)
	h := d.handler()
	tenant := esignTenant("esign-pair")

	// High-assurance ceremony: session created with require_liveness.
	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1","require_liveness":true}`, nil)
	if rr.Code != 201 {
		t.Fatalf("create = %d (%s)", rr.Code, rr.Body.String())
	}
	var created esignSessionBody
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	s := created.Session
	if !s.RequireLiveness {
		t.Fatal("session must carry require_liveness")
	}
	code, ok := snd.OTPFor(s.ID)
	if !ok {
		t.Fatal("mock sender delivered no code")
	}

	// Sign WITHOUT a pairing ticket -> 403 LIVENESS_PAIRING_REQUIRED.
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions/"+s.ID+"/sign", tenant, "rsa-1", "",
		`{"otp":"`+code+`"}`, nil)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// A ticket bound to a DIFFERENT action_ref does not unlock signing.
	wrong := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeESign, "esn-999999")
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions/"+s.ID+"/sign", tenant, "rsa-1", "",
		`{"otp":"`+code+`","liveness_ticket":`+fmt.Sprintf("%q", wrong)+`}`, nil)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// A ticket bound to THIS esign session unlocks signing.
	ticket := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeESign, s.ID)
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions/"+s.ID+"/sign", tenant, "rsa-1", "",
		`{"otp":"`+code+`","liveness_ticket":`+fmt.Sprintf("%q", ticket)+`}`, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("paired sign = %d: %s", rr.Code, rr.Body.String())
	}
	var signed struct {
		Session esign.Session `json:"session"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &signed); err != nil {
		t.Fatal(err)
	}
	if signed.Session.Status != esign.StatusSigned {
		t.Fatalf("session status = %s, want SIGNED", signed.Session.Status)
	}
}

func TestLivenessPairingChallengeRoutes503(t *testing.T) {
	d := newTestDeps() // no liveness/pairing wired
	h := d.handler()
	tenant := fmt.Sprintf("pair-503-%d", time.Now().UnixNano())
	rr := doRole(t, h, http.MethodPost, "/api/v1/liveness/challenges", tenant, "STAFF",
		`{"session_id":"s","action_type":"withdrawal","action_ref":"micropension:x"}`)
	assertCode(t, rr, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED")
	rr = doRole(t, h, http.MethodPost, "/api/v1/liveness/verify", tenant, "STAFF",
		`{"challenge_id":"lc-x","nonce":"`+strings.Repeat("0", 32)+`"}`)
	assertCode(t, rr, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED")
}

func TestLivenessPairingTicketTamperRejected(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-tamp-%d", time.Now().UnixNano())
	pid := fundedMicro(t, d, tenant, 4000000)
	ticket := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeWithdrawal, "micropension:"+pid)
	parts := strings.Split(ticket, ".")
	parts[3] = strings.Repeat("0", len(parts[3])) // forged MAC
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/"+pid+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100000000,"liveness_ticket":`+fmt.Sprintf("%q", strings.Join(parts, "."))+`}`)
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")
}

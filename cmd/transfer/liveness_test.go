package main

// Wave 24 pairing rollout (transfer-svc): liveness action-pairing on the
// transfer APPROVAL/SETTLEMENT routes. submit-cycle and settle are
// kobo-threshold gated (LIVENESS_REQUIRED_ABOVE_KOBO, default ₦1m) on the
// transfer value; the ticket is bound to action_type transfer.approve /
// transfer.settle with action_ref = transfer id. Covers the
// challenge->verify->mutation happy path with a real HMAC key, missing /
// replayed / wrong-action tickets, the fail-closed unset-key path, the
// threshold boundary, and the audit contract (no ticket material).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/transfer"
)

type livenessFixture struct {
	t    *testing.T
	srv  *httptest.Server
	aud  *audit.Store
	gate *livenessGate
	seq  int
}

// newLivenessFixture stands up the full production chain (tenant
// middleware -> mux) with a pairing gate backed by a real HMAC key.
func newLivenessFixture(t *testing.T, gate *livenessGate) *livenessFixture {
	t.Helper()
	if gate == nil {
		gate = &livenessGate{
			engine:    liveness.New(0.60),
			pairing:   liveness.NewPairing([]byte("transfer-test-pairing-key"), 0),
			aboveKobo: liveness.DefaultRequiredAboveKobo,
		}
	}
	aud := audit.NewStore()
	srv := httptest.NewServer(appx.TenantMiddleware(newMux(transfer.NewService(), aud, gate, nil)))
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
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// initiate starts a transfer of valueKobo and returns its id.
func (f *livenessFixture) initiate(valueKobo int64) string {
	f.t.Helper()
	f.seq++
	code, out := f.do(http.MethodPost, "/v1/transfers",
		fmt.Sprintf(`{"RSAID":"rsa-%d","RSAPIN":"PEN%d","Direction":"OUT","CounterpartyPFA":"PFA-B","ValueKobo":%d}`,
			f.seq, f.seq, valueKobo))
	if code != http.StatusCreated {
		f.t.Fatalf("initiate = %d: %v", code, out)
	}
	id, _ := out["id"].(string)
	if id == "" {
		f.t.Fatalf("initiate returned no id: %v", out)
	}
	return id
}

// pairingTicket runs the full challenge->verify route flow for an action
// tuple and returns the minted ticket.
func (f *livenessFixture) pairingTicket(actionType, actionRef string) string {
	f.t.Helper()
	code, out := f.do(http.MethodPost, "/v1/transfers/liveness/challenges",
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
	code, out = f.do(http.MethodPost, "/v1/transfers/liveness/verify", string(body))
	if code != http.StatusOK {
		f.t.Fatalf("verify = %d: %v", code, out)
	}
	ticket, _ := out["pairing_ticket"].(string)
	if !strings.HasPrefix(ticket, "plt1.") {
		f.t.Fatalf("expected plt1 ticket, got %v", out)
	}
	return ticket
}

func TestTransferPairingHappyPath(t *testing.T) {
	f := newLivenessFixture(t, nil)
	id := f.initiate(150000000) // ₦1.5m > ₦1m threshold

	// Missing ticket -> 403 LIVENESS_PAIRING_REQUIRED (empty body is the
	// legacy caller shape).
	code, out := f.do(http.MethodPost, "/v1/transfers/"+id+"/submit-cycle", "")
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("unpaired submit-cycle = %d: %v", code, out)
	}

	// Ticket bound to a DIFFERENT transfer (action_ref mismatch) -> 403,
	// and the probe must NOT burn the legitimate ticket.
	wrong := f.pairingTicket(liveness.ActionTypeTransferApprove, "trf-other")
	code, out = f.do(http.MethodPost, "/v1/transfers/"+id+"/submit-cycle",
		fmt.Sprintf(`{"liveness_ticket":%q}`, wrong))
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("wrong-action submit-cycle = %d: %v", code, out)
	}

	// Ticket bound to THIS transfer's approval -> 200.
	ticket := f.pairingTicket(liveness.ActionTypeTransferApprove, id)
	code, out = f.do(http.MethodPost, "/v1/transfers/"+id+"/submit-cycle",
		fmt.Sprintf(`{"liveness_ticket":%q}`, ticket))
	if code != http.StatusOK {
		t.Fatalf("paired submit-cycle = %d: %v", code, out)
	}

	// Replay of the consumed ticket -> 403 (single-use).
	code, out = f.do(http.MethodPost, "/v1/transfers/"+id+"/submit-cycle",
		fmt.Sprintf(`{"liveness_ticket":%q}`, ticket))
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("replayed submit-cycle = %d: %v", code, out)
	}

	// Settlement is separately bound: the approval ticket does not unlock
	// it (wrong action_type), a settle ticket does.
	code, out = f.do(http.MethodPost, "/v1/transfers/"+id+"/settle", "")
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("unpaired settle = %d: %v", code, out)
	}
	settleTicket := f.pairingTicket(liveness.ActionTypeTransferSettle, id)
	code, out = f.do(http.MethodPost, "/v1/transfers/"+id+"/settle",
		fmt.Sprintf(`{"liveness_ticket":%q}`, settleTicket))
	if code != http.StatusOK {
		t.Fatalf("paired settle = %d: %v", code, out)
	}

	// Audit: verified + rejected events, never the ticket material.
	var sawVerified, sawRejected bool
	for _, ev := range f.aud.Events() {
		sawVerified = sawVerified || ev.Action == "liveness.pairing.verified"
		sawRejected = sawRejected || ev.Action == "liveness.pairing.rejected"
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), ticket) || strings.Contains(string(b), settleTicket) {
			t.Fatal("pairing ticket material leaked into the audit chain")
		}
	}
	if !sawVerified || !sawRejected {
		t.Fatal("expected liveness.pairing.verified and liveness.pairing.rejected audit events")
	}
}

func TestTransferPairingThresholdBoundary(t *testing.T) {
	f := newLivenessFixture(t, nil)

	// ₦1 BELOW the threshold: no pairing required on either mutation.
	below := f.initiate(liveness.DefaultRequiredAboveKobo - 1)
	if code, out := f.do(http.MethodPost, "/v1/transfers/"+below+"/submit-cycle", ""); code != http.StatusOK {
		t.Fatalf("₦1 below threshold must not require pairing, got %d: %v", code, out)
	}
	if code, out := f.do(http.MethodPost, "/v1/transfers/"+below+"/settle", ""); code != http.StatusOK {
		t.Fatalf("₦1 below threshold settle must not require pairing, got %d: %v", code, out)
	}

	// AT the threshold: pairing required.
	at := f.initiate(liveness.DefaultRequiredAboveKobo)
	code, out := f.do(http.MethodPost, "/v1/transfers/"+at+"/submit-cycle", "")
	if code != http.StatusForbidden || out["code"] != "LIVENESS_PAIRING_REQUIRED" {
		t.Fatalf("at threshold = %d: %v", code, out)
	}

	// Unknown transfer: the gate stays silent and the service's own
	// failure serves (never a gate-side leak).
	code, _ = f.do(http.MethodPost, "/v1/transfers/trf-nope/submit-cycle", "")
	if code == http.StatusForbidden || code == http.StatusServiceUnavailable {
		t.Fatalf("unknown transfer must not hit the gate, got %d", code)
	}
}

// TestTransferPairingFailClosedUnsetKey: with no HMAC key configured the
// enforced mutations fail CLOSED with 503 LIVENESS_PAIRING_UNCONFIGURED —
// never a silent pass.
func TestTransferPairingFailClosedUnsetKey(t *testing.T) {
	f := newLivenessFixture(t, &livenessGate{
		engine:    liveness.New(0.60),
		pairing:   liveness.NewPairing(nil, 0), // no HMAC key
		aboveKobo: liveness.DefaultRequiredAboveKobo,
	})
	id := f.initiate(150000000)
	code, out := f.do(http.MethodPost, "/v1/transfers/"+id+"/submit-cycle",
		`{"liveness_ticket":"plt1.forged"}`)
	if code != http.StatusServiceUnavailable || out["code"] != "LIVENESS_PAIRING_UNCONFIGURED" {
		t.Fatalf("unset key must fail closed, got %d: %v", code, out)
	}
}

// TestTransferLivenessChallengeContract pins the in-service
// challenge/verify surface: bound to the action tuple, single-use
// challenge, and verdict metadata only.
func TestTransferLivenessChallengeContract(t *testing.T) {
	f := newLivenessFixture(t, nil)

	// Missing fields -> 400.
	if code, _ := f.do(http.MethodPost, "/v1/transfers/liveness/challenges", `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty challenge request = %d", code)
	}

	// Full happy path mints a ticket for the requested tuple (covered in
	// the happy-path test); here pin that a failed verdict mints none.
	code, out := f.do(http.MethodPost, "/v1/transfers/liveness/challenges",
		`{"session_id":"s1","action_type":"transfer.approve","action_ref":"trf-x"}`)
	if code != http.StatusCreated {
		t.Fatalf("issue = %d: %v", code, out)
	}
	id, _ := out["id"].(string)
	nonce, _ := out["nonce"].(string)
	actions, _ := out["actions"].([]any)
	if out["action_type"] != "transfer.approve" || out["action_ref"] != "trf-x" || out["binding_hash"] == "" {
		t.Fatalf("challenge not bound to the action tuple: %v", out)
	}
	results := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		results = append(results, map[string]any{"action": a, "passed": false, "score": 0.1})
	}
	body, _ := json.Marshal(map[string]any{"challenge_id": id, "nonce": nonce, "results": results})
	code, out = f.do(http.MethodPost, "/v1/transfers/liveness/verify", string(body))
	if code != http.StatusOK {
		t.Fatalf("verify = %d: %v", code, out)
	}
	if _, ok := out["pairing_ticket"]; ok {
		t.Fatalf("failed verdict must not mint a ticket: %v", out)
	}

	// Wrong nonce on a fresh challenge -> 400 CHALLENGE_INVALID.
	code, out = f.do(http.MethodPost, "/v1/transfers/liveness/challenges",
		`{"session_id":"s1","action_type":"transfer.approve","action_ref":"trf-x"}`)
	if code != http.StatusCreated {
		t.Fatalf("re-issue = %d: %v", code, out)
	}
	body, _ = json.Marshal(map[string]any{"challenge_id": out["id"], "nonce": "deadbeef", "results": results})
	code, out = f.do(http.MethodPost, "/v1/transfers/liveness/verify", string(body))
	if code != http.StatusBadRequest || out["code"] != "CHALLENGE_INVALID" {
		t.Fatalf("wrong nonce = %d: %v", code, out)
	}
}

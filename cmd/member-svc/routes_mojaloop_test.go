package main

// Wave 18 route tests: the Mojaloop DFSP connector surface — fail-
// closed wiring, FSPIOP envelopes, idempotent money paths and the
// dual-controlled staff payout. Engine-level coverage lives in
// internal/mojaloop/mojaloop_test.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/mojaloop"
)

// mojaloopTestDeps builds test deps with the Wave 18 engine wired over
// the concrete test ledger (simulator mode — JWS bypassed).
func mojaloopTestDeps(t *testing.T) (*deps, http.Handler) {
	t.Helper()
	d := newTestDeps()
	eng, err := mojaloop.New(mojaloop.Config{DFSPID: "pfa1"},
		ledgerswitch.PostgresBackend{Engine: d.ledger},
		mojaloop.WithResolver(memberPartyResolver{reg: d.members}))
	if err != nil {
		t.Fatal(err)
	}
	d.mojaloop = eng
	// One ACTIVE RSA with an issued PIN and a phone.
	p := d.members.CreatePerson("t1", "Ada Lovelace", "1990-01-01", "2348012345678", "ada@example.com")
	rsa, err := d.members.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.members.AckPIN(rsa.ID, "PEN123"); err != nil {
		t.Fatal(err)
	}
	return d, d.handler()
}

func TestMojaloopUnconfiguredFailsClosed(t *testing.T) {
	h := newTestDeps().handler() // no engine wired
	for _, tc := range []struct {
		method, path, body string
	}{
		{"GET", "/api/v1/mojaloop/parties/MSISDN/2348012345678", ""},
		{"POST", "/api/v1/mojaloop/quotes", `{}`},
		{"POST", "/api/v1/mojaloop/transfers", `{}`},
		{"PUT", "/api/v1/mojaloop/transfers/tx-1", `{}`},
	} {
		rr := do(t, h, tc.method, tc.path, "t1", tc.body)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503", tc.method, tc.path, rr.Code)
		}
	}
}

func TestMojaloopPartyLookup(t *testing.T) {
	_, h := mojaloopTestDeps(t)
	// Unknown MSISDN: fail-closed 404 + FSPIOP 3204.
	rr := do(t, h, "GET", "/api/v1/mojaloop/parties/MSISDN/2348000000000", "t1", "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
	var env mojaloop.ErrorEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.ErrorInformation.ErrorCode != "3204" {
		t.Fatalf("errorCode = %q", env.ErrorInformation.ErrorCode)
	}
	// Known MSISDN resolves to the ACTIVE RSA.
	rr = do(t, h, "GET", "/api/v1/mojaloop/parties/MSISDN/2348012345678", "t1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "vnd.interoperability.parties+json") {
		t.Fatalf("content-type = %q", ct)
	}
	if !strings.Contains(rr.Body.String(), "PEN123") {
		t.Fatalf("body = %s", rr.Body.String())
	}
}

func TestMojaloopQuoteCurrencyReject(t *testing.T) {
	_, h := mojaloopTestDeps(t)
	rr := do(t, h, "POST", "/api/v1/mojaloop/quotes", "t1", `{
		"quoteId":"q-1","amount":{"amount":"100.00","currency":"USD"},
		"payee":{"partyIdInfo":{"partyIdType":"MSISDN","partyIdentifier":"2348012345678"}}}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rr.Code, rr.Body.String())
	}
	var env mojaloop.ErrorEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.ErrorInformation.ErrorCode != "3100" {
		t.Fatalf("errorCode = %q", env.ErrorInformation.ErrorCode)
	}
	// NGN quote succeeds.
	rr = do(t, h, "POST", "/api/v1/mojaloop/quotes", "t1", `{
		"quoteId":"q-2","amount":{"amount":"100.00","currency":"NGN"},
		"payee":{"partyIdInfo":{"partyIdType":"MSISDN","partyIdentifier":"2348012345678"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestMojaloopReceiveReplayNoDoublePost(t *testing.T) {
	d, h := mojaloopTestDeps(t)
	body := `{
		"transferId":"tx-rr-1",
		"amount":{"amount":"500.00","currency":"NGN"},
		"condition":"cond","fulfilment":"ful",
		"payer":{"partyIdInfo":{"partyIdentifier":"2348077777777"}},
		"payee":{"partyIdInfo":{"partyIdentifier":"PEN123"}}}`
	rr := do(t, h, "POST", "/api/v1/mojaloop/transfers", "t1", body)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Replay: 200 DUPLICATE, no double posting.
	rr = do(t, h, "POST", "/api/v1/mojaloop/transfers", "t1", body)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "DUPLICATE") {
		t.Fatalf("replay status = %d body = %s", rr.Code, rr.Body.String())
	}
	count := 0
	for _, e := range d.ledger.Entries() {
		if e.Reference == "mojaloop:in:tx-rr-1" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("inbound postings = %d (double post!)", count)
	}
}

// doStaff issues one JSON request with dev staff identity headers
// (devMode=true in newTestDeps reifies them), mirroring doISPO.
func doMojaloopStaff(t *testing.T, h http.Handler, method, path, body, actor string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor-Role", "STAFF")
	req.Header.Set("X-Actor", actor)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestMojaloopPayoutDualControlAndSettle(t *testing.T) {
	d, h := mojaloopTestDeps(t)
	// Dual control: approved_by must differ from the requester.
	rr := doMojaloopStaff(t, h, "POST", "/api/v1/benefits/bc-1/mojaloop-payout",
		`{"rsa_pin":"PEN123","amount_kobo":15000,"counterparty_msisdn":"2348011111111","approved_by":"ops-1"}`, "ops-1")
	if rr.Code != http.StatusConflict {
		t.Fatalf("dual-control status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
	// Proper dual control: reserve posts and (simulator loopback) the
	// transfer settles synchronously.
	rr = doMojaloopStaff(t, h, "POST", "/api/v1/benefits/bc-1/mojaloop-payout",
		`{"rsa_pin":"PEN123","amount_kobo":15000,"counterparty_msisdn":"2348011111111","approved_by":"ops-2"}`, "ops-1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Transfer mojaloop.Transfer `json:"transfer"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Transfer.TransferID == "" {
		t.Fatal("no transfer id")
	}
	// Staff status read: settled via the loopback callback.
	req := doMojaloopStaff(t, h, "GET", "/api/v1/mojaloop/transfers/"+out.Transfer.TransferID, "", "ops-1")
	if req.Code != http.StatusOK {
		t.Fatalf("status read = %d (%s)", req.Code, req.Body.String())
	}
	// Ledger refs: reserve + settle, exactly once each.
	var reserve, settle int
	for _, e := range d.ledger.Entries() {
		if e.Reference == "mojaloop:out:"+out.Transfer.TransferID {
			reserve++
		}
		if e.Reference == fmt.Sprintf("mojaloop:out:%s:settle", out.Transfer.TransferID) {
			settle++
		}
	}
	if reserve != 1 || settle != 1 {
		t.Fatalf("reserve=%d settle=%d (want 1/1)", reserve, settle)
	}
}

func TestMojaloopTransferCallbackReversal(t *testing.T) {
	d, h := mojaloopTestDeps(t)
	// Use a recording hub client so the test drives the callback.
	hub := &staticHubClient{}
	eng, err := mojaloop.New(mojaloop.Config{DFSPID: "pfa1"},
		ledgerswitch.PostgresBackend{Engine: d.ledger},
		mojaloop.WithResolver(memberPartyResolver{reg: d.members}),
		mojaloop.WithHubClient(hub))
	if err != nil {
		t.Fatal(err)
	}
	d.mojaloop = eng
	tr, err := eng.Payout(context.Background(), "t1", "PEN123", 40000, "2348022222222")
	if err != nil {
		t.Fatal(err)
	}
	// Hub aborts.
	rr := do(t, h, "PUT", "/api/v1/mojaloop/transfers/"+tr.TransferID, "t1",
		`{"transferState":"ABORTED"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("callback status = %d (%s)", rr.Code, rr.Body.String())
	}
	got, ok, _ := eng.Get(context.Background(), "t1", tr.TransferID)
	if !ok || got.State != mojaloop.StateReversed {
		t.Fatalf("state = %+v ok=%v", got, ok)
	}
	// Replay: duplicate, no second reversal.
	rr = do(t, h, "PUT", "/api/v1/mojaloop/transfers/"+tr.TransferID, "t1",
		`{"transferState":"ABORTED"}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "DUPLICATE") {
		t.Fatalf("replay status = %d body = %s", rr.Code, rr.Body.String())
	}
	var rev int
	for _, e := range d.ledger.Entries() {
		if e.Reference == fmt.Sprintf("mojaloop:out:%s:reversal", tr.TransferID) {
			rev++
		}
	}
	if rev != 1 {
		t.Fatalf("reversals = %d (double reversal!)", rev)
	}
}

// staticHubClient accepts the POST and delivers no callback.
type staticHubClient struct{}

func (staticHubClient) PostTransfer(_ context.Context, _ mojaloop.TransferRequest) error {
	return nil
}

func (staticHubClient) PostBulkTransfer(_ context.Context, _ mojaloop.BulkTransferRequest) error {
	return nil
}

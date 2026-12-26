package main

// Wave 20 route tests: FSPIOP /bulkTransfers + /transactionRequests —
// all-or-nothing batches, batch idempotency/conflicts, the member
// request-to-pay approve→payout flow, decline terminality and the
// OwnsRSA ownership gate. Engine-level coverage lives in
// internal/mojaloop/{bulk,txnrequest}_test.go.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/mojaloop"
)

// doMojaloopMember issues one JSON request as a MEMBER (dev bridge:
// X-Actor is the person id the OwnsRSA check matches).
func doMojaloopMember(t *testing.T, h http.Handler, method, path, body, personID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor", personID)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func bulkBody(bulkID string, items ...string) string {
	var sb strings.Builder
	sb.WriteString(`{"bulkTransferId":"` + bulkID + `","individualTransfers":[`)
	for i, it := range items {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(it)
	}
	sb.WriteString("]}")
	return sb.String()
}

func bulkItem(id, amount string) string {
	return `{"transferId":"` + id + `","amount":{"amount":"` + amount + `","currency":"NGN"},` +
		`"condition":"c","fulfilment":"f",` +
		`"payer":{"partyIdInfo":{"partyIdentifier":"2348077777777"}},` +
		`"payee":{"partyIdInfo":{"partyIdentifier":"PEN123"}}}`
}

func TestMojaloopWave20UnconfiguredFailsClosed(t *testing.T) {
	h := newTestDeps().handler() // no engine wired
	for _, tc := range []struct {
		method, path, body string
	}{
		{"POST", "/api/v1/mojaloop/bulkTransfers", `{}`},
		{"PUT", "/api/v1/mojaloop/bulkTransfers/b-1", `{}`},
		{"POST", "/api/v1/mojaloop/transactionRequests", `{}`},
		{"PUT", "/api/v1/mojaloop/transactionRequests/t-1", `{}`},
		{"GET", "/api/v1/mojaloop/transaction-requests", ""},
		{"POST", "/api/v1/mojaloop/transaction-requests/t-1/approve", `{}`},
		{"POST", "/api/v1/mojaloop/transaction-requests/t-1/decline", `{}`},
	} {
		rr := do(t, h, tc.method, tc.path, "t1", tc.body)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503", tc.method, tc.path, rr.Code)
		}
	}
}

func TestMojaloopBulkAllOrNothingAndReplay(t *testing.T) {
	d, h := mojaloopTestDeps(t)
	// One bad item (unresolvable payee RSA) → 404, NOTHING posts.
	bad := strings.Replace(bulkItem("blk-r-1", "100.00"), "PEN123", "PEN_NOPE", 1)
	rr := do(t, h, "POST", "/api/v1/mojaloop/bulkTransfers", "t1",
		bulkBody("bulk-aon", bulkItem("blk-r-0", "50.00"), bad))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("all-or-nothing status = %d, want 404 (%s)", rr.Code, rr.Body.String())
	}
	for _, e := range d.ledger.Entries() {
		if strings.HasPrefix(e.Reference, "mojaloop:in:blk-r-") {
			t.Fatalf("posting %s exists despite the failed batch", e.Reference)
		}
	}
	// Good bulk → 202 APPLIED with per-item results.
	good := bulkBody("bulk-1", bulkItem("blk-1", "100.00"), bulkItem("blk-2", "200.00"))
	rr = do(t, h, "POST", "/api/v1/mojaloop/bulkTransfers", "t1", good)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Status                    string `json:"status"`
		BulkTransferID            string `json:"bulkTransferId"`
		IndividualTransferResults []struct {
			TransferID string `json:"transferId"`
			Result     string `json:"result"`
		} `json:"individualTransferResults"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != "APPLIED" || out.BulkTransferID != "bulk-1" || len(out.IndividualTransferResults) != 2 {
		t.Fatalf("out = %+v", out)
	}
	for _, r := range out.IndividualTransferResults {
		if r.Result != "APPLIED" {
			t.Fatalf("item result = %+v", r)
		}
	}
	// Identical replay → 200 DUPLICATE, no double posting.
	rr = do(t, h, "POST", "/api/v1/mojaloop/bulkTransfers", "t1", good)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "DUPLICATE") {
		t.Fatalf("replay status = %d body = %s", rr.Code, rr.Body.String())
	}
	count := 0
	for _, e := range d.ledger.Entries() {
		if strings.HasPrefix(e.Reference, "mojaloop:in:blk-") {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("inbound postings = %d (double post!)", count)
	}
	// Different content under the same bulkTransferId → 409.
	rr = do(t, h, "POST", "/api/v1/mojaloop/bulkTransfers", "t1",
		bulkBody("bulk-1", bulkItem("blk-other", "100.00")))
	if rr.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
	// Individual-vs-bulk conflict: post individually, then a bulk
	// carrying the same transferId → 409.
	solo := `{"transferId":"solo-rt-1","amount":{"amount":"10.00","currency":"NGN"},` +
		`"condition":"c","fulfilment":"f",` +
		`"payer":{"partyIdInfo":{"partyIdentifier":"2348077777777"}},` +
		`"payee":{"partyIdInfo":{"partyIdentifier":"PEN123"}}}`
	if rr := do(t, h, "POST", "/api/v1/mojaloop/transfers", "t1", solo); rr.Code != http.StatusAccepted {
		t.Fatalf("solo receive status = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = do(t, h, "POST", "/api/v1/mojaloop/bulkTransfers", "t1",
		bulkBody("bulk-conf", bulkItem("solo-rt-1", "10.00")))
	if rr.Code != http.StatusConflict {
		t.Fatalf("individual-vs-bulk status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
}

// txnReqBody builds the FSPIOP transactionRequests body for the seeded
// member (PEN123 = Ada in mojaloopTestDeps).
func txnReqBody(id string) string {
	return `{"transactionRequestId":"` + id + `","amount":{"amount":"250.00","currency":"NGN"},` +
		`"payer":{"partyIdInfo":{"partyIdentifier":"PEN123"}},` +
		`"payee":{"partyIdInfo":{"partyIdentifier":"2348011111111"}}}`
}

func TestMojaloopTxnRequestApproveFlow(t *testing.T) {
	d, h := mojaloopTestDeps(t)
	// Inbound request-to-pay from the hub → 202.
	rr := do(t, h, "POST", "/api/v1/mojaloop/transactionRequests", "t1", txnReqBody("txn-r-1"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("receive status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Replay → 200 DUPLICATE.
	if rr := do(t, h, "POST", "/api/v1/mojaloop/transactionRequests", "t1", txnReqBody("txn-r-1")); rr.Code != http.StatusOK {
		t.Fatalf("receive replay status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Conflict: different content under the same id → 409.
	if rr := do(t, h, "POST", "/api/v1/mojaloop/transactionRequests", "t1",
		strings.Replace(txnReqBody("txn-r-1"), "250.00", "251.00", 1)); rr.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
	// The seeded member's person id drives the OwnsRSA dev bridge.
	var memberID string
	for _, p := range d.members.ListPersons("t1") {
		memberID = p.ID
	}
	// Member list (own RSA) → the PENDING request.
	rr = doMojaloopMember(t, h, "GET", "/api/v1/mojaloop/transaction-requests?rsa_pin=PEN123", "", memberID)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "txn-r-1") {
		t.Fatalf("member list status = %d body = %s", rr.Code, rr.Body.String())
	}
	// A member without the rsa_pin → 400; another member → 403 on
	// approve.
	rr = doMojaloopMember(t, h, "GET", "/api/v1/mojaloop/transaction-requests", "", memberID)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("list without rsa_pin status = %d, want 400", rr.Code)
	}
	rr = doMojaloopMember(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-r-1/approve", `{}`, "someone-else")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("other-member approve status = %d, want 403 (%s)", rr.Code, rr.Body.String())
	}
	// Approve own → payout through the existing payer path (sim
	// loopback settles synchronously).
	rr = doMojaloopMember(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-r-1/approve", `{}`, memberID)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve status = %d (%s)", rr.Code, rr.Body.String())
	}
	var approved struct {
		Status  string              `json:"status"`
		Request mojaloop.TxnRequest `json:"request"`
		Payout  mojaloop.Transfer   `json:"payout"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &approved); err != nil {
		t.Fatal(err)
	}
	if approved.Status != "APPLIED" || approved.Request.State != mojaloop.TxnStateApproved ||
		approved.Request.TransferID == "" || approved.Payout.TransferID != approved.Request.TransferID {
		t.Fatalf("approved = %+v", approved)
	}
	// The approve response carries the RESERVED snapshot taken before
	// the hub call; the sim loopback settles it synchronously — the
	// staff status read shows SETTLED.
	rr = doMojaloopStaff(t, h, "GET", "/api/v1/mojaloop/transfers/"+approved.Payout.TransferID, "", "ops-1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "SETTLED") {
		t.Fatalf("payout status = %d body = %s, want SETTLED (sim loopback)", rr.Code, rr.Body.String())
	}
	// Approval replay → DUPLICATE, no second payout.
	rr = doMojaloopMember(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-r-1/approve", `{}`, memberID)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "DUPLICATE") {
		t.Fatalf("approve replay status = %d body = %s", rr.Code, rr.Body.String())
	}
	// WORM: decline on the APPROVED request → 409.
	rr = doMojaloopMember(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-r-1/decline", `{}`, memberID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("decline-after-approve status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
	// Staff list-all sees the request.
	rr = doMojaloopStaff(t, h, "GET", "/api/v1/mojaloop/transaction-requests", "", "ops-1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "txn-r-1") {
		t.Fatalf("staff list status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestMojaloopTxnRequestDeclineTerminal(t *testing.T) {
	d, h := mojaloopTestDeps(t)
	if rr := do(t, h, "POST", "/api/v1/mojaloop/transactionRequests", "t1", txnReqBody("txn-dec-1")); rr.Code != http.StatusAccepted {
		t.Fatalf("receive status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Staff list-all sees the PENDING request.
	if rr := doMojaloopStaff(t, h, "GET", "/api/v1/mojaloop/transaction-requests", "", "ops-1"); rr.Code != http.StatusOK ||
		!strings.Contains(rr.Body.String(), "txn-dec-1") {
		t.Fatalf("staff list status = %d body = %s", rr.Code, rr.Body.String())
	}
	// Decline → DECLINED terminal (staff pass the ownership gate).
	rr := doMojaloopStaff(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-dec-1/decline", `{}`, "ops-1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "DECLINED") {
		t.Fatalf("decline status = %d body = %s", rr.Code, rr.Body.String())
	}
	// Decline replay → DUPLICATE.
	rr = doMojaloopStaff(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-dec-1/decline", `{}`, "ops-1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "DUPLICATE") {
		t.Fatalf("decline replay status = %d body = %s", rr.Code, rr.Body.String())
	}
	// WORM: approve after decline → 409, no payout posted.
	rr = doMojaloopStaff(t, h, "POST", "/api/v1/mojaloop/transaction-requests/txn-dec-1/approve", `{}`, "ops-1")
	if rr.Code != http.StatusConflict {
		t.Fatalf("approve-after-decline status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
	for _, e := range d.ledger.Entries() {
		if strings.HasPrefix(e.Reference, "mojaloop:out:") {
			t.Fatalf("payout ref %s exists for a declined request", e.Reference)
		}
	}
}

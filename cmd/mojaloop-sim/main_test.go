package main

// Wave 20 sim tests: the deterministic /bulkTransfers +
// /transactionRequests endpoints — validation, storage and the async
// DFSP callback delivery.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/mojaloop"
)

// dfspSink records the callbacks the sim hub delivers to the DFSP.
type dfspSink struct {
	mu    sync.Mutex
	paths []string
}

func (d *dfspSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.paths = append(d.paths, r.Method+" "+r.URL.Path)
	d.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (d *dfspSink) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		for _, p := range d.paths {
			if p == want {
				d.mu.Unlock()
				return
			}
		}
		d.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	t.Fatalf("callback %s never delivered; got %v", want, d.paths)
}

func newTestSim(t *testing.T) (*sim, *dfspSink) {
	t.Helper()
	sink := &dfspSink{}
	dfsp := httptest.NewServer(sink)
	t.Cleanup(dfsp.Close)
	return &sim{
		parties:     map[string]map[string]string{},
		quotes:      map[string]any{},
		transfers:   map[string]*simTransfer{},
		bulks:       map[string]*simBulk{},
		txnRequests: map[string]*simTxnRequest{},
		dfspURL:     dfsp.URL,
		tenant:      "t1",
		hubID:       "hub",
		hc:          &http.Client{Timeout: 2 * time.Second},
	}, sink
}

func TestSimBulkTransfer(t *testing.T) {
	s, sink := newTestSim(t)
	h := s.mux()
	body := `{"bulkTransferId":"bulk-sim-1","individualTransfers":[
		{"transferId":"sim-b-1","amount":{"amount":"100.00","currency":"NGN"}},
		{"transferId":"sim-b-2","amount":{"amount":"50.00","currency":"NGN"}}]}`
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/bulkTransfers", strings.NewReader(body))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	// Per-item callbacks land on the EXISTING /transfers/{id} path with
	// the deterministic fulfilment; the bulk summary follows.
	sink.waitFor(t, "PUT /api/v1/mojaloop/transfers/sim-b-1")
	sink.waitFor(t, "PUT /api/v1/mojaloop/transfers/sim-b-2")
	sink.waitFor(t, "PUT /api/v1/mojaloop/bulkTransfers/bulk-sim-1")
	// The deterministic fulfilment is the same one the engine's
	// SimHubClient loopback uses.
	s.mu.Lock()
	tr := s.transfers["sim-b-1"]
	s.mu.Unlock()
	if tr == nil || tr.State != "COMMITTED" || tr.Fulfilment != mojaloop.SimFulfilment("sim-b-1") {
		t.Fatalf("transfer = %+v", tr)
	}
	// Validation: USD is rejected, nothing stored.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/bulkTransfers", strings.NewReader(
		`{"bulkTransferId":"bulk-usd","individualTransfers":[{"transferId":"x","amount":{"amount":"1.00","currency":"USD"}}]}`))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("USD status = %d, want 400", rr.Code)
	}
	s.mu.Lock()
	_, ok := s.bulks["bulk-usd"]
	s.mu.Unlock()
	if ok {
		t.Fatal("USD batch stored despite rejection")
	}
	// Status read.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/bulkTransfers/bulk-sim-1", nil)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "bulk-sim-1") {
		t.Fatalf("bulk status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestSimTransactionRequest(t *testing.T) {
	s, sink := newTestSim(t)
	h := s.mux()
	body := `{"transactionRequestId":"txn-sim-1","amount":{"amount":"250.00","currency":"NGN"},
		"payer":{"partyIdInfo":{"partyIdentifier":"PEN123"}},
		"payee":{"partyIdInfo":{"partyIdentifier":"2348011111111"}}}`
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/transactionRequests", strings.NewReader(body))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		TransactionRequestID string `json:"transactionRequestId"`
		TransactionState     string `json:"transactionState"`
	}
	raw, _ := io.ReadAll(rr.Result().Body)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.TransactionRequestID != "txn-sim-1" || out.TransactionState != "RECEIVED" {
		t.Fatalf("out = %+v", out)
	}
	// The request is forwarded to the DFSP's request-to-pay intake.
	sink.waitFor(t, "POST /api/v1/mojaloop/transactionRequests")
	s.mu.Lock()
	tr := s.txnRequests["txn-sim-1"]
	s.mu.Unlock()
	if tr == nil || tr.State != "RECEIVED" {
		t.Fatalf("txn request = %+v", tr)
	}
	// USD is rejected.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/transactionRequests", strings.NewReader(
		strings.Replace(body, "NGN", "USD", 1)))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("USD status = %d, want 400", rr.Code)
	}
}

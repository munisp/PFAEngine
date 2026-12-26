// mojaloop-sim: lightweight local Mojaloop hub simulator (Wave 18,
// docs/MOJALOOP.md — simulator quickstart). It speaks the FSPIOP
// shapes (application/vnd.interoperability.*) for parties, quotes and
// transfers, keeps everything in memory, and delivers deterministic
// PUT /transfers/{id} callbacks (transferState COMMITTED + a
// deterministic fulfilment) back to the DFSP — the same callback the
// production hub delivers. Dev/compose/e2e only; the production hub is
// external (MOJALOOP_HUB_URL on member-svc).
//
// Env:
//
//	PORT               listen port (default 8099)
//	MOJALOOP_DFSP_URL  DFSP callback base URL (default
//	                   http://member-svc:8096); the callback targets
//	                   {MOJALOOP_DFSP_URL}/api/v1/mojaloop/transfers/{id}
//	MOJALOOP_SIM_TENANT  X-Tenant-ID sent on callbacks (default demo)
//	SIM_HUB_ID         hub participant id (default "hub")
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/mojaloop"
)

// simTransfer is one stored transfer plus its callback outcome.
type simTransfer struct {
	TransferID string `json:"transferId"`
	PayerFsp   string `json:"payerFsp"`
	PayeeFsp   string `json:"payeeFsp"`
	Amount     struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	} `json:"amount"`
	State      string    `json:"transferState"` // RECEIVED | COMMITTED | ABORTED
	Fulfilment string    `json:"fulfilment"`
	ReceivedAt time.Time `json:"received_at"`
}

// simBulk is one stored /bulkTransfers batch (Wave 20) — the items
// themselves live in the transfers map keyed by transferId.
type simBulk struct {
	BulkTransferID string    `json:"bulkTransferId"`
	ItemIDs        []string  `json:"item_ids"`
	State          string    `json:"bulkTransferState"` // RECEIVED | COMPLETED
	ReceivedAt     time.Time `json:"received_at"`
}

// simTxnRequest is one stored /transactionRequests (request-to-pay,
// Wave 20) the sim hub forwards to the DFSP.
type simTxnRequest struct {
	TxnRequestID string `json:"transactionRequestId"`
	State        string `json:"transactionState"` // RECEIVED
	ReceivedAt   time.Time
}

type sim struct {
	mu          sync.Mutex
	parties     map[string]map[string]string // idType -> idValue -> fspId
	quotes      map[string]any
	transfers   map[string]*simTransfer
	bulks       map[string]*simBulk
	txnRequests map[string]*simTxnRequest
	dfspURL     string
	tenant      string
	hubID       string
	hc          *http.Client
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	s := &sim{
		parties:     map[string]map[string]string{},
		quotes:      map[string]any{},
		transfers:   map[string]*simTransfer{},
		bulks:       map[string]*simBulk{},
		txnRequests: map[string]*simTxnRequest{},
		dfspURL:     strings.TrimRight(env("MOJALOOP_DFSP_URL", "http://member-svc:8096"), "/"),
		tenant:      env("MOJALOOP_SIM_TENANT", "demo"),
		hubID:       env("SIM_HUB_ID", "hub"),
		hc:          &http.Client{Timeout: 5 * time.Second},
	}
	mux := s.mux()
	addr := ":" + env("PORT", "8099")
	log.Printf("mojaloop-sim: listening %s hub=%s dfsp=%s", addr, s.hubID, s.dfspURL)
	log.Fatal(http.ListenAndServe(addr, mux))
}

// mux builds the sim hub's route table (extracted for hermetic tests).
func (s *sim) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"mojaloop-sim"}`))
	})
	mux.HandleFunc("GET /parties/{idType}/{id}", s.lookupParty)
	mux.HandleFunc("PUT /sim/parties/{idType}/{id}", s.registerParty) // test/dev registration
	mux.HandleFunc("POST /quotes", s.quote)
	mux.HandleFunc("POST /transfers", s.transfer)
	mux.HandleFunc("PUT /transfers/{id}", s.fulfil) // DFSP-side fulfil passthrough
	mux.HandleFunc("GET /transfers/{id}", s.transferStatus)
	// Wave 20: bulk transfers + transaction-requests (request-to-pay).
	mux.HandleFunc("POST /bulkTransfers", s.bulkTransfer)
	mux.HandleFunc("GET /bulkTransfers/{id}", s.bulkStatus)
	mux.HandleFunc("POST /transactionRequests", s.transactionRequest)
	return mux
}

// fspiop writes a body with the FSPIOP content type.
func fspiop(w http.ResponseWriter, status int, resource string, v any) {
	w.Header().Set("Content-Type", "application/vnd.interoperability."+resource+"+json;version=1.0")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *sim) lookupParty(w http.ResponseWriter, r *http.Request) {
	idType := strings.ToUpper(r.PathValue("idType"))
	id := r.PathValue("id")
	s.mu.Lock()
	fsp, ok := s.parties[idType][id]
	s.mu.Unlock()
	if !ok {
		fspiop(w, http.StatusNotFound, "parties", mojaloop.NewError("3204", "party not registered with the sim hub"))
		return
	}
	fspiop(w, http.StatusOK, "parties", map[string]any{
		"party": map[string]any{
			"partyIdInfo": map[string]any{"partyIdType": idType, "partyIdentifier": id, "fspId": fsp},
		},
	})
}

// registerParty seeds a party → DFSP mapping (dev/test helper; not part
// of the FSPIOP surface).
func (s *sim) registerParty(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FspID string `json:"fspId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.FspID == "" {
		in.FspID = "pfaengine"
	}
	idType := strings.ToUpper(r.PathValue("idType"))
	s.mu.Lock()
	m := s.parties[idType]
	if m == nil {
		m = map[string]string{}
		s.parties[idType] = m
	}
	m[r.PathValue("id")] = in.FspID
	s.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
}

// quote mints a quote id + deterministic condition and echoes the
// request back with a zero fee (the DFSP quotes its own fees; the sim
// hub only validates the shape).
func (s *sim) quote(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fspiop(w, http.StatusBadRequest, "quotes", mojaloop.NewError("3100", "bad quotes body"))
		return
	}
	quoteID, _ := body["quoteId"].(string)
	if quoteID == "" {
		quoteID = "q-" + time.Now().UTC().Format("20060102150405.000000000")
	}
	condition := mojaloop.SimFulfilment(quoteID) // deterministic per quote
	s.mu.Lock()
	s.quotes[quoteID] = map[string]any{"condition": condition, "body": body}
	s.mu.Unlock()
	body["condition"] = condition
	body["expiration"] = time.Now().UTC().Add(10 * time.Minute)
	fspiop(w, http.StatusOK, "quotes", body)
}

// transfer accepts POST /transfers (payer DFSP → hub) and delivers the
// COMMITTED + fulfilment callback to the paying DFSP — the production
// hub's async loop, made deterministic and (nearly) synchronous.
func (s *sim) transfer(w http.ResponseWriter, r *http.Request) {
	var tr simTransfer
	if err := json.NewDecoder(r.Body).Decode(&tr); err != nil || tr.TransferID == "" {
		fspiop(w, http.StatusBadRequest, "transfers", mojaloop.NewError("3100", "bad transfers body"))
		return
	}
	if tr.Amount.Currency != "NGN" {
		fspiop(w, http.StatusBadRequest, "transfers", mojaloop.NewError("3100", "sim hub settles NGN only"))
		return
	}
	tr.State = "RECEIVED"
	tr.Fulfilment = mojaloop.SimFulfilment(tr.TransferID)
	tr.ReceivedAt = time.Now().UTC()
	s.mu.Lock()
	s.transfers[tr.TransferID] = &tr
	s.mu.Unlock()
	// Deterministic callback: COMMITTED + fulfilment, delivered async
	// (mirrors the real hub; the DFSP side is idempotent).
	go s.callback(tr.TransferID, "COMMITTED", tr.Fulfilment)
	fspiop(w, http.StatusAccepted, "transfers", map[string]any{
		"transferId": tr.TransferID, "transferState": "RECEIVED",
	})
}

// callback PUTs the transfer state + fulfilment to the DFSP's
// hub-facing callback route.
func (s *sim) callback(transferID, state, fulfilment string) {
	body, _ := json.Marshal(map[string]any{
		"transferState": state, "fulfilment": fulfilment,
		"completedTimestamp": time.Now().UTC(),
	})
	url := s.dfspURL + "/api/v1/mojaloop/transfers/" + transferID
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		log.Printf("mojaloop-sim: callback build %s: %v", transferID, err)
		return
	}
	ct := "application/vnd.interoperability.transfers+json;version=1.0"
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", ct)
	req.Header.Set("FSPIOP-Source", s.hubID)
	req.Header.Set("X-Tenant-ID", s.tenant)
	resp, err := s.hc.Do(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	tr, ok := s.transfers[transferID]
	if !ok {
		return
	}
	if err != nil {
		tr.State = "ABORTED"
		log.Printf("mojaloop-sim: callback %s failed: %v (state ABORTED)", transferID, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		tr.State = state
	} else {
		tr.State = "ABORTED"
		log.Printf("mojaloop-sim: callback %s status %d (state ABORTED)", transferID, resp.StatusCode)
	}
}

// fulfil is the DFSP→hub fulfil passthrough (payee-side commit); the
// sim hub records the terminal state.
func (s *sim) fulfil(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TransferState string `json:"transferState"`
		Fulfilment    string `json:"fulfilment"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fspiop(w, http.StatusBadRequest, "transfers", mojaloop.NewError("3100", "bad fulfil body"))
		return
	}
	s.mu.Lock()
	tr, ok := s.transfers[r.PathValue("id")]
	if ok {
		tr.State = strings.ToUpper(in.TransferState)
		if in.Fulfilment != "" {
			tr.Fulfilment = in.Fulfilment
		}
	}
	s.mu.Unlock()
	if !ok {
		fspiop(w, http.StatusNotFound, "transfers", mojaloop.NewError("3208", "unknown transfer"))
		return
	}
	fspiop(w, http.StatusOK, "transfers", map[string]any{"transferState": tr.State})
}

// transferStatus exposes the sim hub's view of one transfer.
func (s *sim) transferStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	tr, ok := s.transfers[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		fspiop(w, http.StatusNotFound, "transfers", mojaloop.NewError("3208", "unknown transfer"))
		return
	}
	fspiop(w, http.StatusOK, "transfers", tr)
}

// ---------------------------------------------------------------------
// Wave 20: /bulkTransfers + /transactionRequests (deterministic).
// ---------------------------------------------------------------------

// bulkTransfer accepts POST /bulkTransfers (payer DFSP → hub), stores
// every item, and delivers the deterministic per-item COMMITTED +
// fulfilment callbacks to the DFSP (keyed by transferId on the EXISTING
// /transfers/{id} path), followed by one PUT /bulkTransfers/{id}
// summary callback — the production hub's async loop, made
// deterministic and (nearly) synchronous.
func (s *sim) bulkTransfer(w http.ResponseWriter, r *http.Request) {
	var in struct {
		BulkTransferID      string        `json:"bulkTransferId"`
		IndividualTransfers []simTransfer `json:"individualTransfers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil ||
		in.BulkTransferID == "" || len(in.IndividualTransfers) == 0 {
		fspiop(w, http.StatusBadRequest, "bulkTransfers", mojaloop.NewError("3100", "bad bulkTransfers body"))
		return
	}
	for _, tr := range in.IndividualTransfers {
		if tr.Amount.Currency != "NGN" {
			fspiop(w, http.StatusBadRequest, "bulkTransfers", mojaloop.NewError("3100", "sim hub settles NGN only"))
			return
		}
	}
	b := &simBulk{
		BulkTransferID: in.BulkTransferID,
		State:          "RECEIVED",
		ReceivedAt:     time.Now().UTC(),
	}
	s.mu.Lock()
	for i := range in.IndividualTransfers {
		tr := in.IndividualTransfers[i]
		tr.State = "RECEIVED"
		tr.Fulfilment = mojaloop.SimFulfilment(tr.TransferID)
		tr.ReceivedAt = time.Now().UTC()
		item := tr
		s.transfers[item.TransferID] = &item
		b.ItemIDs = append(b.ItemIDs, item.TransferID)
	}
	s.bulks[b.BulkTransferID] = b
	s.mu.Unlock()
	// Deterministic per-item callbacks (the DFSP side is idempotent).
	for _, id := range b.ItemIDs {
		id := id
		go func() {
			s.callback(id, "COMMITTED", mojaloop.SimFulfilment(id))
		}()
	}
	go s.bulkCallback(b.BulkTransferID, b.ItemIDs)
	fspiop(w, http.StatusAccepted, "bulkTransfers", map[string]any{
		"bulkTransferId": b.BulkTransferID, "bulkTransferState": "RECEIVED",
	})
}

// bulkCallback PUTs the bulk summary to the DFSP's hub-facing bulk
// callback route.
func (s *sim) bulkCallback(bulkID string, itemIDs []string) {
	results := make([]map[string]any, 0, len(itemIDs))
	for _, id := range itemIDs {
		results = append(results, map[string]any{
			"transferId": id, "transferState": "COMMITTED",
			"fulfilment": mojaloop.SimFulfilment(id),
		})
	}
	body, _ := json.Marshal(map[string]any{
		"bulkTransferId": bulkID, "bulkTransferState": "COMPLETED",
		"individualTransferResults": results,
		"completedTimestamp":        time.Now().UTC(),
	})
	s.put(http.MethodPut, bulkCallbackURL(s.dfspURL, bulkID), "bulkTransfers", body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.bulks[bulkID]; ok {
		b.State = "COMPLETED"
	}
}

// bulkCallbackURL is the DFSP's hub-facing bulk callback route.
func bulkCallbackURL(dfspURL, bulkID string) string {
	return dfspURL + "/api/v1/mojaloop/bulkTransfers/" + bulkID
}

// bulkStatus exposes the sim hub's view of one batch.
func (s *sim) bulkStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	b, ok := s.bulks[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		fspiop(w, http.StatusNotFound, "bulkTransfers", mojaloop.NewError("3208", "unknown bulk transfer"))
		return
	}
	fspiop(w, http.StatusOK, "bulkTransfers", b)
}

// transactionRequest accepts POST /transactionRequests (payee FSP →
// hub: a counterparty asks one of OUR members to pay) and forwards it
// to the DFSP's request-to-pay intake — the deterministic dev/e2e
// trigger for the Wave 20 flow.
func (s *sim) transactionRequest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TxnRequestID string `json:"transactionRequestId"`
		Amount       struct {
			Amount   string `json:"amount"`
			Currency string `json:"currency"`
		} `json:"amount"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, &in) != nil || in.TxnRequestID == "" {
		fspiop(w, http.StatusBadRequest, "transactionRequests", mojaloop.NewError("3100", "bad transactionRequests body"))
		return
	}
	if in.Amount.Currency != "NGN" {
		fspiop(w, http.StatusBadRequest, "transactionRequests", mojaloop.NewError("3100", "sim hub settles NGN only"))
		return
	}
	tr := &simTxnRequest{
		TxnRequestID: in.TxnRequestID, State: "RECEIVED", ReceivedAt: time.Now().UTC(),
	}
	s.mu.Lock()
	s.txnRequests[tr.TxnRequestID] = tr
	s.mu.Unlock()
	// Forward the request to the DFSP's intake (async, mirrors the
	// hub's inter-DFSP hop; the DFSP side is idempotent).
	go s.put(http.MethodPost, s.dfspURL+"/api/v1/mojaloop/transactionRequests", "transactionRequests", raw)
	fspiop(w, http.StatusAccepted, "transactionRequests", map[string]any{
		"transactionRequestId": tr.TxnRequestID, "transactionState": "RECEIVED",
	})
}

// put delivers one FSPIOP callback to an arbitrary URL (PUT bulk
// summary / POST transaction-request forwarding), mirroring callback().
func (s *sim) put(method, url, resource string, body []byte) {
	req, err := http.NewRequestWithContext(context.Background(), method, url, bytes.NewReader(body))
	if err != nil {
		log.Printf("mojaloop-sim: %s build %s: %v", resource, url, err)
		return
	}
	ct := "application/vnd.interoperability." + resource + "+json;version=1.0"
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", ct)
	req.Header.Set("FSPIOP-Source", s.hubID)
	req.Header.Set("X-Tenant-ID", s.tenant)
	resp, err := s.hc.Do(req)
	if err != nil {
		log.Printf("mojaloop-sim: %s %s failed: %v", resource, url, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("mojaloop-sim: %s %s status %d", resource, url, resp.StatusCode)
	}
}

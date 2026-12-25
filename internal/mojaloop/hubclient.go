package mojaloop

// hubclient.go — the outbound hub client seam. httpHubClient speaks
// FSPIOP (application/vnd.interoperability.transfers+json) with the
// contract headers; SimHubClient is the deterministic loopback for
// simulator mode, tests and dev (the standalone hub lives in
// cmd/mojaloop-sim).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// TransferRequest is the outbound FSPIOP POST /transfers body
// (trimmed; amounts are decimal naira strings on the wire per the
// FSPIOP amount type — integer kobo internally, DA-03).
type TransferRequest struct {
	TransferID  string     `json:"transferId"`
	PayerDFSP   string     `json:"payerFsp"`
	PayeeMSISDN string     `json:"payeeMsisdn"`
	Tenant      string     `json:"-"` // loopback callback scoping (SimHubClient)
	Amount      money.Kobo `json:"-"`
	Currency    string     `json:"-"`
}

// HubClient is the outbound hub seam (fail-closed: any non-2xx or
// transport error is an error; the caller reverses the reserve).
type HubClient interface {
	PostTransfer(ctx context.Context, tr TransferRequest) error
}

// httpHubClient is the production FSPIOP client.
type httpHubClient struct {
	base   string
	dfspID string
	hc     *http.Client
}

// NewHTTPHubClient builds the hub client with the MOJALOOP_TIMEOUT
// (default 5s) applied to every call.
func NewHTTPHubClient(baseURL, dfspID string, timeout time.Duration) HubClient {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &httpHubClient{
		base:   strings.TrimRight(baseURL, "/"),
		dfspID: dfspID,
		hc:     &http.Client{Timeout: timeout},
	}
}

// transferBody is the wire body (FSPIOP amount is a decimal string in
// major units — naira with 2 decimals, derived from integer kobo).
type transferBody struct {
	TransferID string `json:"transferId"`
	PayerFsp   string `json:"payerFsp"`
	PayeeFsp   string `json:"payeeFsp"`
	Amount     struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	} `json:"amount"`
	Payee struct {
		PartyIDInfo struct {
			PartyIDType     string `json:"partyIdType"`
			PartyIdentifier string `json:"partyIdentifier"`
		} `json:"partyIdInfo"`
	} `json:"payee"`
}

// PostTransfer sends POST {hub}/transfers with the FSPIOP headers.
// FAIL-CLOSED: any transport error or non-2xx response is an error
// (the payer path reverses the reserve).
func (c *httpHubClient) PostTransfer(ctx context.Context, tr TransferRequest) error {
	var body transferBody
	body.TransferID = tr.TransferID
	body.PayerFsp = c.dfspID
	body.PayeeFsp = "hub"
	body.Amount.Amount = tr.Amount.Naira()
	body.Amount.Currency = tr.Currency
	body.Payee.PartyIDInfo.PartyIDType = "MSISDN"
	body.Payee.PartyIDInfo.PartyIdentifier = tr.PayeeMSISDN
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/transfers", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	ct := "application/vnd.interoperability.transfers+json;version=1.0"
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", ct)
	req.Header.Set("FSPIOP-Source", c.dfspID)
	req.Header.Set("FSPIOP-Destination", "hub")
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("mojaloop: hub POST /transfers: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("mojaloop: hub POST /transfers status %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// SimHubClient is the deterministic loopback for simulator mode and
// tests: it accepts the transfer and immediately delivers the
// COMMITTED + fulfil callback into the engine (synchronously by
// default so tests are deterministic; Sync=false delivers in a
// goroutine, mirroring the real hub's async callback).
type SimHubClient struct {
	Engine *Engine
	// Sync delivers the callback synchronously (default when the struct
	// is built with just Engine); false delivers in a goroutine.
	Sync bool
}

// SimFulfilment derives the deterministic simulator fulfilment for a
// transfer (base64url(sha256("mojaloop-sim:"+transferID))).
func SimFulfilment(transferID string) string {
	sum := sha256.Sum256([]byte("mojaloop-sim:" + transferID))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// PostTransfer records nothing durable — the engine's reserve is the
// anchor — and delivers the COMMITTED + fulfil callback (the same
// callback shape cmd/mojaloop-sim PUTs back over HTTP).
func (s SimHubClient) PostTransfer(ctx context.Context, tr TransferRequest) error {
	if s.Engine == nil {
		return fmt.Errorf("mojaloop: sim hub client has no engine")
	}
	deliver := func() {
		if _, err := s.Engine.MarkState(ctx, tr.Tenant, tr.TransferID, StateCommitted); err != nil {
			log.Printf("mojaloop: sim callback mark COMMITTED %s: %v", tr.TransferID, err)
			return
		}
		if _, _, err := s.Engine.FulfilCallback(ctx, tr.Tenant, tr.TransferID, SimFulfilment(tr.TransferID)); err != nil {
			log.Printf("mojaloop: sim callback fulfil %s: %v", tr.TransferID, err)
		}
	}
	if s.Sync {
		deliver()
	} else {
		go deliver()
	}
	return nil
}

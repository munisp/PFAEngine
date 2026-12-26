package main

// routes_mojaloop_bulk.go — Wave 20: FSPIOP /bulkTransfers +
// /transactionRequests (request-to-pay) surface on top of the Wave 18
// Mojaloop DFSP connector (internal/mojaloop, docs/MOJALOOP.md).
//
// Hub-facing endpoints are mounted PUBLIC like the rest of the FSPIOP
// surface (the hub cannot hold a bearer token) but every request is
// verified through the engine's JWS seam (fail-closed in hub mode).
// Member-facing transaction-request routes (list / approve / decline)
// stay AUTHENTICATED and act on the member's own RSA via the existing
// claims/OwnsRSA pattern (unknown linkage fails closed); staff may
// list all.
//
// Money: batch items post through the SAME ledger paths as single
// transfers (Dr mojaloop-hub-clearing:{dfsp} / Cr member-rsa:{member},
// ref mojaloop:in:{transferId} on receive; reserve ref
// mojaloop:out:{transferId} on payout). Approving a transaction
// request converts it into an outbound payout through the existing
// payer path (fail-closed: hub unreachable → reserve reversed, the
// request stays PENDING).

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/mojaloop"
)

// ---------------------------------------------------------------------
// Hub-facing: POST /api/v1/mojaloop/bulkTransfers
// ---------------------------------------------------------------------

// mojaloopReceiveBulkTransfer handles POST /api/v1/mojaloop/bulkTransfers
// — the payee-side batch receive. ALL-OR-NOTHING: one bad item fails the
// whole batch with NOTHING posted. IDEMPOTENT by bulkTransferId:
// identical replay → 200 DUPLICATE (no re-posting); conflicting content
// or an individually-posted item transferId → 409.
func (d *deps) mojaloopReceiveBulkTransfer(w http.ResponseWriter, r *http.Request) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	body, err := verifyMojaloopJWS(eng, r)
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, err)
		return
	}
	var in struct {
		BulkTransferID      string `json:"bulkTransferId"`
		IndividualTransfers []struct {
			TransferID string       `json:"transferId"`
			Amount     fspiopAmount `json:"amount"`
			Condition  string       `json:"condition"`
			Fulfilment string       `json:"fulfilment"`
			Payer      struct {
				PartyIDInfo struct {
					PartyIdentifier string `json:"partyIdentifier"`
				} `json:"partyIdInfo"`
			} `json:"payer"`
			Payee struct {
				PartyIDInfo struct {
					PartyIdentifier string `json:"partyIdentifier"`
				} `json:"partyIdInfo"`
			} `json:"payee"`
		} `json:"individualTransfers"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad bulkTransfers body"))
		return
	}
	bulk := mojaloop.BulkTransfer{BulkTransferID: strings.TrimSpace(in.BulkTransferID)}
	for _, it := range in.IndividualTransfers {
		amount, err := it.Amount.kobo()
		if err != nil {
			writeFSPIOPError(w, http.StatusBadRequest, errors.Join(mojaloop.ErrInvalidAmount, err))
			return
		}
		bulk.Items = append(bulk.Items, mojaloop.IncomingTransfer{
			TransferID:  it.TransferID,
			PayerMSISDN: it.Payer.PartyIDInfo.PartyIdentifier,
			PayeeRSA:    it.Payee.PartyIDInfo.PartyIdentifier,
			Amount:      amount,
			Currency:    strings.ToUpper(strings.TrimSpace(it.Amount.Currency)),
			Condition:   it.Condition,
			Fulfilment:  it.Fulfilment,
		})
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	b, results, res, err := eng.ReceiveBulkTransfer(r.Context(), tenant, bulk)
	if err != nil {
		writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
		return
	}
	out := map[string]any{
		"bulkTransferId":                 b.BulkTransferID,
		"individualTransferResults":      results,
		"individualTransferResultsCount": len(results),
	}
	if res == mojaloop.ResultDuplicate {
		out["status"] = "DUPLICATE"
		writeFSPIOP(w, http.StatusOK, "bulkTransfers", out)
		return
	}
	out["status"] = "APPLIED"
	writeFSPIOP(w, http.StatusAccepted, "bulkTransfers", out)
}

// mojaloopBulkCallback handles PUT /api/v1/mojaloop/bulkTransfers/{id}
// — the hub's batch callback. Per-item outcomes are applied through the
// EXISTING per-transfer transitions (MarkState + FulfilCallback keyed
// by transferId), so this route is idempotent like the single-transfer
// callback.
func (d *deps) mojaloopBulkCallback(w http.ResponseWriter, r *http.Request) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	body, err := verifyMojaloopJWS(eng, r)
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, err)
		return
	}
	var in struct {
		BulkTransferState         string `json:"bulkTransferState"`
		IndividualTransferResults []struct {
			TransferID    string `json:"transferId"`
			TransferState string `json:"transferState"`
			Fulfilment    string `json:"fulfilment"`
		} `json:"individualTransferResults"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad bulk callback body"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	applied := 0
	for _, it := range in.IndividualTransferResults {
		switch strings.ToUpper(strings.TrimSpace(it.TransferState)) {
		case "COMMITTED", "ABORTED":
			to := mojaloop.StateCommitted
			if strings.ToUpper(strings.TrimSpace(it.TransferState)) == "ABORTED" {
				to = mojaloop.StateAborted
			}
			if _, err := eng.MarkState(r.Context(), tenant, it.TransferID, to); err != nil &&
				!errors.Is(err, mojaloop.ErrIllegalTransition) {
				writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
				return
			}
			if _, _, err := eng.FulfilCallback(r.Context(), tenant, it.TransferID, it.Fulfilment); err != nil {
				writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
				return
			}
			applied++
		default:
			writeFSPIOPError(w, http.StatusBadRequest,
				errors.Join(mojaloop.ErrIllegalTransition, errors.New("transferState must be COMMITTED or ABORTED")))
			return
		}
	}
	writeFSPIOP(w, http.StatusOK, "bulkTransfers", map[string]any{
		"status": "APPLIED", "bulkTransferId": r.PathValue("id"), "applied": applied,
	})
}

// ---------------------------------------------------------------------
// Hub-facing: POST/PUT /api/v1/mojaloop/transactionRequests
// ---------------------------------------------------------------------

// mojaloopTxnRequestReceive handles POST
// /api/v1/mojaloop/transactionRequests — inbound request-to-pay: a
// counterparty asks one of our members to pay. The member RSA (payer)
// must resolve ACTIVE — fail-closed 404 (3204) otherwise. IDEMPOTENT
// by transactionRequestId: identical replay → 200 DUPLICATE; different
// content → 409.
func (d *deps) mojaloopTxnRequestReceive(w http.ResponseWriter, r *http.Request) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	body, err := verifyMojaloopJWS(eng, r)
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, err)
		return
	}
	var in struct {
		TxnRequestID string       `json:"transactionRequestId"`
		Amount       fspiopAmount `json:"amount"`
		Payer        struct {
			PartyIDInfo struct {
				PartyIdentifier string `json:"partyIdentifier"`
			} `json:"partyIdInfo"`
		} `json:"payer"`
		Payee struct {
			PartyIDInfo struct {
				PartyIdentifier string `json:"partyIdentifier"`
			} `json:"partyIdInfo"`
		} `json:"payee"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad transactionRequests body"))
		return
	}
	amount, err := in.Amount.kobo()
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.Join(mojaloop.ErrInvalidAmount, err))
		return
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	tr, res, err := eng.TransactionRequest(r.Context(), tenant, mojaloop.TxnRequestInput{
		TxnRequestID: strings.TrimSpace(in.TxnRequestID),
		PayerRSA:     in.Payer.PartyIDInfo.PartyIdentifier,
		PayeeMSISDN:  in.Payee.PartyIDInfo.PartyIdentifier,
		Amount:       amount,
		Currency:     strings.ToUpper(strings.TrimSpace(in.Amount.Currency)),
	})
	if err != nil {
		writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
		return
	}
	if res == mojaloop.ResultDuplicate {
		writeFSPIOP(w, http.StatusOK, "transactionRequests", map[string]any{"status": "DUPLICATE", "request": tr})
		return
	}
	writeFSPIOP(w, http.StatusAccepted, "transactionRequests", map[string]any{"status": "APPLIED", "request": tr})
}

// mojaloopTxnRequestCallback handles PUT
// /api/v1/mojaloop/transactionRequests/{id} — the hub's request-status
// callback. transactionState REJECTED declines a PENDING request
// (idempotent); anything else is acknowledged with the current state.
func (d *deps) mojaloopTxnRequestCallback(w http.ResponseWriter, r *http.Request) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	body, err := verifyMojaloopJWS(eng, r)
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, err)
		return
	}
	var in struct {
		TransactionState string `json:"transactionState"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad transaction-request callback body"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	if strings.EqualFold(strings.TrimSpace(in.TransactionState), "REJECTED") {
		tr, _, err := eng.DeclineTxnRequest(r.Context(), tenant, id)
		if err != nil && !errors.Is(err, mojaloop.ErrIllegalTransition) {
			writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
			return
		} else if err == nil {
			writeFSPIOP(w, http.StatusOK, "transactionRequests", map[string]any{"status": "APPLIED", "request": tr})
			return
		}
		// Terminal-but-not-declined (APPROVED): fall through to the
		// state read — the request is already final.
	}
	tr, ok, err := eng.GetTxnRequest(r.Context(), tenant, id)
	if err != nil {
		writeFSPIOPError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		writeFSPIOPError(w, http.StatusNotFound, errors.Join(mojaloop.ErrTxnRequestNotFound, errors.New(id)))
		return
	}
	writeFSPIOP(w, http.StatusOK, "transactionRequests", map[string]any{"status": "ACKNOWLEDGED", "request": tr})
}

// ---------------------------------------------------------------------
// Member/staff-facing: GET/POST /api/v1/mojaloop/transaction-requests
// ---------------------------------------------------------------------

// mojaloopOwnsRequestRSA gates member actions on a transaction
// request's RSA: staff pass; a member claim must own the RSA (person
// id or RSA id — Wave-6 OwnsRSA; unknown linkage fails closed 403).
func (d *deps) mojaloopOwnsRequestRSA(w http.ResponseWriter, r *http.Request, rsaPIN string) bool {
	cl := authn.ClaimsOf(r)
	if cl == nil || cl.HasStaffRole() {
		return true
	}
	rsa, ok := d.members.RSAByPIN(rsaPIN)
	if !ok || (!cl.OwnsRSA(rsa.PersonID) && !cl.OwnsRSA(rsa.ID)) {
		httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
			errors.New("members may only act on transaction requests for their own RSA"))
		return false
	}
	return true
}

// mojaloopListTxnRequests handles GET
// /api/v1/mojaloop/transaction-requests?rsa_pin=PEN... — staff list
// all (optionally filtered); a member MUST pass rsa_pin for their own
// RSA (403 otherwise).
func (d *deps) mojaloopListTxnRequests(w http.ResponseWriter, r *http.Request) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	rsaPIN := strings.TrimSpace(r.URL.Query().Get("rsa_pin"))
	cl := authn.ClaimsOf(r)
	staff := cl == nil || cl.HasStaffRole()
	if !staff {
		if rsaPIN == "" {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
				errors.New("rsa_pin is required for member transaction-request listing"))
			return
		}
		if !d.mojaloopOwnsRequestRSA(w, r, rsaPIN) {
			return
		}
	}
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	requests := eng.ListTxnRequests(r.Context(), tenant, rsaPIN)
	if requests == nil {
		requests = []mojaloop.TxnRequest{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"requests": requests})
}

// mojaloopApproveTxnRequest handles POST
// /api/v1/mojaloop/transaction-requests/{id}/approve — converts a
// PENDING request into an OUTBOUND PAYOUT through the existing payer
// path (fail-closed: hub unreachable → reserve reversed, the request
// stays PENDING, 502 surfaces). Member acts on their OWN RSA (OwnsRSA);
// staff may approve any.
func (d *deps) mojaloopApproveTxnRequest(w http.ResponseWriter, r *http.Request) {
	d.decideTxnRequest(w, r, true)
}

// mojaloopDeclineTxnRequest handles POST
// /api/v1/mojaloop/transaction-requests/{id}/decline — terminal
// DECLINED (WORM): the request can never pay or re-open. Same
// ownership gate as approve.
func (d *deps) mojaloopDeclineTxnRequest(w http.ResponseWriter, r *http.Request) {
	d.decideTxnRequest(w, r, false)
}

// decideTxnRequest is the shared approve/decline handler.
func (d *deps) decideTxnRequest(w http.ResponseWriter, r *http.Request, approve bool) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	req, ok, err := eng.GetTxnRequest(r.Context(), tenant, id)
	if err != nil {
		httpsrv.WriteError(w, http.StatusInternalServerError, "INTERNAL", err)
		return
	}
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.Join(mojaloop.ErrTxnRequestNotFound, errors.New(id)))
		return
	}
	// Members may only decide their OWN RSA's requests; staff pass.
	if !d.mojaloopOwnsRequestRSA(w, r, req.RSAPIN) {
		return
	}
	if approve {
		tr, payout, res, err := eng.ApproveTxnRequest(r.Context(), tenant, id)
		if err != nil {
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, mojaloop.ErrIllegalTransition):
				status = http.StatusConflict
			case errors.Is(err, mojaloop.ErrTxnRequestNotFound):
				status = http.StatusNotFound
			case errors.Is(err, mojaloop.ErrInvalidAmount), errors.Is(err, mojaloop.ErrPartyNotFound):
				status = mojaloop.HTTPStatus(err)
			}
			httpsrv.WriteError(w, status, "MOJALOOP_TXN_APPROVE_FAILED", err)
			return
		}
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
			"status": string(res), "request": tr, "payout": payout,
		})
		return
	}
	tr, res, err := eng.DeclineTxnRequest(r.Context(), tenant, id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, mojaloop.ErrIllegalTransition) {
			status = http.StatusConflict
		}
		httpsrv.WriteError(w, status, "MOJALOOP_TXN_DECLINE_FAILED", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"status": string(res), "request": tr})
}

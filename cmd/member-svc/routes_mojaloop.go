package main

// routes_mojaloop.go — Wave 18: Mojaloop DFSP connector surface
// (internal/mojaloop, docs/MOJALOOP.md).
//
// Hub-facing FSPIOP endpoints (parties / quotes / transfers) are
// mounted PUBLIC (the hub cannot hold a bearer token) but every request
// is verified through the engine's JWS seam (FSPIOP-Signature compact
// JWS, Ed25519 — fail-closed in hub mode; bypassed with a loud boot log
// in simulator mode). Errors are FSPIOP errorInformation envelopes.
//
// Money paths: inbound transfers post Dr mojaloop-hub-clearing:{dfsp} /
// Cr member-rsa:{member} (ref mojaloop:in:{transferId}); outbound
// payouts reserve Dr member-rsa:{member} / Cr mojaloop-hub-payable:{dfsp}
// (ref mojaloop:out:{transferId}) and settle/reverse on the hub
// callback. All postings route through d.moneyLedger() — the Wave 16
// ledgerswitch backend — so TigerBeetle is primary in dual mode
// (mirroring the Mojaloop Foundation's hub-side MySQL→TigerBeetle
// migration; see docs/MOJALOOP.md).
//
// The staff payout route (POST /api/v1/benefits/{id}/mojaloop-payout)
// runs under the existing staff + dual-control convention (approved_by
// must differ from the requesting actor, 409 DUAL_CONTROL — mirroring
// the ISPO waiver rule) and fails closed when the hub is unreachable
// (the reserve is reversed before the error surfaces).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/fraud"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/mojaloop"
	"github.com/munisp/pfaengine/internal/money"
)

// fspiopSignatureHeader is the Mojaloop JWS signature header (FSPIOP
// v1.0).
const fspiopSignatureHeader = "FSPIOP-Signature"

var errMojaloopUnconfigured = errors.New("mojaloop engine not configured")

// memberPartyResolver is the engine's PartyResolver seam over the
// member registry (fail-closed: any miss is mojaloop.ErrPartyNotFound).
type memberPartyResolver struct{ reg *member.Registry }

// partyFor maps a registry RSA onto the engine Party. MemberID is the
// person id — the ledger account anchor is the platform's existing
// member-rsa:{personID} convention (openMemberAccounts).
func (r memberPartyResolver) partyFor(rsa *member.RSA, idType, idValue string) mojaloop.Party {
	p := mojaloop.Party{
		IDType: idType, IDValue: idValue,
		RSAPIN: rsa.PIN, MemberID: rsa.PersonID,
		Active: rsa.Status == "ACTIVE",
	}
	if person, ok := r.reg.Person(rsa.PersonID); ok {
		p.DisplayName = person.FullName
	}
	return p
}

// ResolveRSA maps a PenCom RSA PIN to a party (payout initiation).
func (r memberPartyResolver) ResolveRSA(ctx context.Context, tenant, rsaPIN string) (mojaloop.Party, error) {
	rsa, ok := r.reg.RSAByPIN(rsaPIN)
	if !ok || rsa.TenantID != tenant {
		return mojaloop.Party{}, errors.Join(mojaloop.ErrPartyNotFound, errors.New("unknown RSA PIN"))
	}
	return r.partyFor(rsa, "PERSONAL", rsaPIN), nil
}

// ResolveParty maps an FSPIOP (idType, idValue) pair to a party:
// MSISDN scans the tenant's person phones; BUSINESS/PERSONAL resolve by
// RSA PIN or person id. Fail-closed on any miss.
func (r memberPartyResolver) ResolveParty(ctx context.Context, tenant, idType, idValue string) (mojaloop.Party, error) {
	switch strings.ToUpper(strings.TrimSpace(idType)) {
	case "MSISDN":
		for _, p := range r.reg.ListPersons(tenant) {
			if p.Phone != idValue {
				continue
			}
			rsa, ok := r.reg.RSAByPerson(p.ID)
			if !ok || rsa.TenantID != tenant {
				return mojaloop.Party{}, errors.Join(mojaloop.ErrPartyNotFound, errors.New("no RSA for party"))
			}
			return r.partyFor(rsa, "MSISDN", idValue), nil
		}
	case "BUSINESS", "PERSONAL":
		if rsa, ok := r.reg.RSAByPIN(idValue); ok && rsa.TenantID == tenant {
			return r.partyFor(rsa, strings.ToUpper(idType), idValue), nil
		}
		if rsa, ok := r.reg.RSAByPerson(idValue); ok && rsa.TenantID == tenant {
			return r.partyFor(rsa, strings.ToUpper(idType), idValue), nil
		}
	}
	return mojaloop.Party{}, errors.Join(mojaloop.ErrPartyNotFound,
		errors.New("no ACTIVE RSA for "+idType+" "+idValue))
}

// mojaloopEngine returns the wired engine or fails closed with 503.
func (d *deps) mojaloopEngine(w http.ResponseWriter) *mojaloop.Engine {
	if d.mojaloop == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "MOJALOOP_UNCONFIGURED", errMojaloopUnconfigured)
		return nil
	}
	return d.mojaloop
}

// mojaloopEnsureRestored lazily rehydrates the tenant (same convention
// as ispoEnsureRestored).
func mojaloopEnsureRestored(ctx context.Context, eng *mojaloop.Engine, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: mojaloop restore %s: %v", tenant, err)
	}
}

// writeFSPIOPError renders the FSPIOP errorInformation envelope.
func writeFSPIOPError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(mojaloop.ErrorFor(err))
}

// writeFSPIOP renders a success body with the FSPIOP content type.
func writeFSPIOP(w http.ResponseWriter, status int, resource string, v any) {
	w.Header().Set("Content-Type", "application/vnd.interoperability."+resource+"+json;version=1.0")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// verifyMojaloopJWS reads the body (bounded) and runs the engine's JWS
// seam. Simulator mode bypasses (logged at engine construction); hub
// mode fails closed on any signature problem.
func verifyMojaloopJWS(eng *mojaloop.Engine, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if err := eng.VerifyRequest(body, r.Header.Get(fspiopSignatureHeader)); err != nil {
		return nil, err
	}
	return body, nil
}

// fspiopAmount is the FSPIOP {"amount":{"amount","currency"}} shape.
type fspiopAmount struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

// kobo parses the decimal naira string into integer kobo (DA-03).
func (a fspiopAmount) kobo() (money.Kobo, error) { return money.ParseKobo(a.Amount) }

// mojaloopLookupParty handles GET
// /api/v1/mojaloop/parties/{idType}/{id} — the hub's party lookup:
// MSISDN/BUSINESS/PERSONAL → ACTIVE RSA. Fail-closed 404 (FSPIOP 3204)
// on any miss.
func (d *deps) mojaloopLookupParty(w http.ResponseWriter, r *http.Request) {
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	if _, err := verifyMojaloopJWS(eng, r); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	party, err := eng.LookupParty(r.Context(), tenant, r.PathValue("idType"), r.PathValue("id"))
	if err != nil {
		writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
		return
	}
	writeFSPIOP(w, http.StatusOK, "parties", map[string]any{
		"party": map[string]any{
			"partyIdInfo": map[string]any{
				"partyIdType":     strings.ToUpper(r.PathValue("idType")),
				"partyIdentifier": r.PathValue("id"),
				"fspId":           eng.DFSPID(),
			},
			"personalInfo": map[string]any{
				"complexName": map[string]any{"firstName": party.DisplayName},
			},
			// Platform extension block (audit anchor; not in FSPIOP core).
			"extensionList": map[string]any{
				"rsaPin":   party.RSAPIN,
				"memberId": party.MemberID,
			},
		},
	})
}

// mojaloopQuote handles POST /api/v1/mojaloop/quotes — NGN-only,
// positive-amount fee quotes (FSPIOP 3100 on validation failures).
func (d *deps) mojaloopQuote(w http.ResponseWriter, r *http.Request) {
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
		QuoteID       string       `json:"quoteId"`
		TransactionID string       `json:"transactionId"`
		Amount        fspiopAmount `json:"amount"`
		Payer         struct {
			PartyIDInfo struct {
				PartyIDType     string `json:"partyIdType"`
				PartyIdentifier string `json:"partyIdentifier"`
			} `json:"partyIdInfo"`
		} `json:"payer"`
		Payee struct {
			PartyIDInfo struct {
				PartyIDType     string `json:"partyIdType"`
				PartyIdentifier string `json:"partyIdentifier"`
			} `json:"partyIdInfo"`
		} `json:"payee"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad quotes body"))
		return
	}
	amount, err := in.Amount.kobo()
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.Join(mojaloop.ErrInvalidAmount, err))
		return
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	q, err := eng.Quote(r.Context(), tenant, mojaloop.QuoteRequest{
		QuoteID:       in.QuoteID,
		TransactionID: in.TransactionID,
		PayerIDType:   in.Payer.PartyIDInfo.PartyIDType,
		PayerIDValue:  in.Payer.PartyIDInfo.PartyIdentifier,
		PayeeIDType:   in.Payee.PartyIDInfo.PartyIDType,
		PayeeIDValue:  in.Payee.PartyIDInfo.PartyIdentifier,
		Amount:        amount,
		Currency:      strings.ToUpper(strings.TrimSpace(in.Amount.Currency)),
	})
	if err != nil {
		writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
		return
	}
	writeFSPIOP(w, http.StatusOK, "quotes", map[string]any{
		"quotation": map[string]any{
			"quoteId":            q.QuoteID,
			"transferAmount":     map[string]any{"amount": q.TransferAmount.Naira(), "currency": q.Currency},
			"payeeFspFee":        map[string]any{"amount": q.PayeeFspFee.Naira(), "currency": q.Currency},
			"payeeFspCommission": map[string]any{"amount": q.PayeeFspCommission.Naira(), "currency": q.Currency},
			"expiration":         q.Expiration,
		},
	})
}

// mojaloopReceiveTransfer handles POST /api/v1/mojaloop/transfers —
// the payee-side receive. Applied → 202; idempotent replay → 200
// DUPLICATE (no double posting).
func (d *deps) mojaloopReceiveTransfer(w http.ResponseWriter, r *http.Request) {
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
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad transfers body"))
		return
	}
	amount, err := in.Amount.kobo()
	if err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.Join(mojaloop.ErrInvalidAmount, err))
		return
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	tr, res, err := eng.ReceiveTransfer(r.Context(), tenant, mojaloop.IncomingTransfer{
		TransferID:  in.TransferID,
		PayerMSISDN: in.Payer.PartyIDInfo.PartyIdentifier,
		PayeeRSA:    in.Payee.PartyIDInfo.PartyIdentifier,
		Amount:      amount,
		Currency:    strings.ToUpper(strings.TrimSpace(in.Amount.Currency)),
		Condition:   in.Condition,
		Fulfilment:  in.Fulfilment,
	})
	if err != nil {
		writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
		return
	}
	if res == mojaloop.ResultDuplicate {
		writeFSPIOP(w, http.StatusOK, "transfers", map[string]any{"status": "DUPLICATE", "transfer": tr})
		return
	}
	writeFSPIOP(w, http.StatusAccepted, "transfers", map[string]any{"status": "APPLIED", "transfer": tr})
}

// mojaloopTransferCallback handles PUT /api/v1/mojaloop/transfers/{id}
// — the hub's transfer callback. transferState COMMITTED settles the
// reserve; ABORTED reverses it. Idempotent: terminal replays are 200
// DUPLICATE.
func (d *deps) mojaloopTransferCallback(w http.ResponseWriter, r *http.Request) {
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
		TransferState string `json:"transferState"`
		Fulfilment    string `json:"fulfilment"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeFSPIOPError(w, http.StatusBadRequest, errors.New("bad callback body"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	switch strings.ToUpper(strings.TrimSpace(in.TransferState)) {
	case "COMMITTED":
		if _, err := eng.MarkState(r.Context(), tenant, id, mojaloop.StateCommitted); err != nil &&
			!errors.Is(err, mojaloop.ErrIllegalTransition) {
			writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
			return
		}
	case "ABORTED":
		if _, err := eng.MarkState(r.Context(), tenant, id, mojaloop.StateAborted); err != nil &&
			!errors.Is(err, mojaloop.ErrIllegalTransition) {
			writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
			return
		}
	default:
		writeFSPIOPError(w, http.StatusBadRequest,
			errors.Join(mojaloop.ErrIllegalTransition, errors.New("transferState must be COMMITTED or ABORTED")))
		return
	}
	tr, res, err := eng.FulfilCallback(r.Context(), tenant, id, in.Fulfilment)
	if err != nil {
		writeFSPIOPError(w, mojaloop.HTTPStatus(err), err)
		return
	}
	if res == mojaloop.ResultDuplicate {
		writeFSPIOP(w, http.StatusOK, "transfers", map[string]any{"status": "DUPLICATE", "transfer": tr})
		return
	}
	writeFSPIOP(w, http.StatusOK, "transfers", map[string]any{"status": "APPLIED", "transfer": tr})
}

// mojaloopTransferStatus handles GET /api/v1/mojaloop/transfers/{id}
// — staff status read.
func (d *deps) mojaloopTransferStatus(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	tr, ok, err := eng.Get(r.Context(), tenant, r.PathValue("id"))
	if err != nil {
		writeFSPIOPError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		writeFSPIOPError(w, http.StatusNotFound,
			errors.Join(mojaloop.ErrTransferNotFound, errors.New(r.PathValue("id"))))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"transfer": tr})
}

// mojaloopBenefitPayout handles POST
// /api/v1/benefits/{id}/mojaloop-payout — staff benefit payout to a
// counterparty MSISDN via the hub. Dual control: approved_by must be a
// distinct staff identity from the requester (409 DUAL_CONTROL,
// mirroring the ISPO waiver convention). FAIL-CLOSED when the hub is
// unreachable: the engine reverses the reserve and this route surfaces
// 502 MOJALOOP_HUB.
func (d *deps) mojaloopBenefitPayout(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.mojaloopEngine(w)
	if eng == nil {
		return
	}
	var in struct {
		RSAPIN             string `json:"rsa_pin"`
		AmountKobo         int64  `json:"amount_kobo"`
		CounterpartyMSISDN string `json:"counterparty_msisdn"`
		ApprovedBy         string `json:"approved_by"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	actor := actorOf(r)
	approver := strings.TrimSpace(in.ApprovedBy)
	if approver == "" || approver == actor {
		httpsrv.WriteError(w, http.StatusConflict, "DUAL_CONTROL",
			errors.New("mojaloop payout requires a distinct approved_by (dual control)"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	benefitID := r.PathValue("id")
	mojaloopEnsureRestored(r.Context(), eng, tenant)
	tr, err := eng.Payout(r.Context(), tenant, strings.TrimSpace(in.RSAPIN),
		money.Kobo(in.AmountKobo), strings.TrimSpace(in.CounterpartyMSISDN))
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, mojaloop.ErrInvalidAmount) || errors.Is(err, mojaloop.ErrPartyNotFound) {
			status = mojaloop.HTTPStatus(err)
		}
		httpsrv.WriteError(w, status, "MOJALOOP_PAYOUT_FAILED", err)
		return
	}
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: actor, Action: "mojaloop.benefit_payout",
		EntityType: "benefit_claim", EntityID: benefitID,
		After: map[string]any{
			"transfer_id":  tr.TransferID,
			"rsa_pin":      tr.RSAPIN,
			"amount_kobo":  int64(tr.Amount),
			"counterparty": tr.Counterparty,
			"approved_by":  approver,
			"ledger_ref":   tr.LedgerRef(),
		},
	})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"transfer": tr})
}

// mojaloopFraudHook maps engine feature events onto the contribution
// fraud-feature stream (async — the engine guarantees it never blocks).
func (d *deps) mojaloopFraudHook(ev mojaloop.FeatureEvent) {
	if d.fraud == nil {
		return
	}
	kind := "TRANSFER"
	if ev.Direction == mojaloop.DirectionIn {
		kind = "CONTRIBUTION"
	}
	score, signals, c := d.fraud.Score(fraud.Tx{
		TenantID: ev.TenantID, MemberID: ev.MemberID, Kind: kind,
		Amount: ev.Amount, Channel: "MOJALOOP", At: ev.At,
	})
	if c != nil {
		log.Printf("member-svc: mojaloop fraud case %s opened (score=%d signals=%v transfer=%s)",
			c.ID, score, signals, ev.TransferID)
	}
}

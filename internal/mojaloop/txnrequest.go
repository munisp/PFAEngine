package mojaloop

// txnrequest.go — Wave 20: FSPIOP /transactionRequests (request-to-pay;
// docs/MOJALOOP.md). A counterparty asks one of our members to pay:
// the hub POSTs a transaction request, the engine records it PENDING
// after validating the member RSA (the payer) exists and is ACTIVE, and
// the member-facing routes then approve (converting the request into an
// OUTBOUND PAYOUT through the existing payer path — reserve Dr
// member-rsa:{member} / Cr mojaloop-hub-payable:{dfsp}, ref
// mojaloop:out:{transferId}, hub call, per-transfer fulfil callback) or
// decline (terminal DECLINED).
//
// WORM: APPROVED and DECLINED are both terminal — an approved request
// can never re-pay, a declined request never re-opens (trigger
// reject_mojaloop_bulk_terminal_mutation in db/migrations/0039).
//
// Idempotency: txnRequestId is the anchor — an identical replay is
// ResultDuplicate, a replay with different content is ErrBulkConflict
// (409, the shared idempotency-conflict sentinel).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// TxnState is the transaction-request lifecycle
// (db/migrations/0039_mojaloop_bulk.sql, table mojaloop_txn_request).
type TxnState string

const (
	TxnStatePending  TxnState = "PENDING"  // recorded, awaiting member decision
	TxnStateApproved TxnState = "APPROVED" // terminal: converted into an outbound payout
	TxnStateDeclined TxnState = "DECLINED" // terminal: member declined
)

// Terminal marks both money-final request states — WORM-frozen at the
// DB layer.
func (s TxnState) Terminal() bool { return s == TxnStateApproved || s == TxnStateDeclined }

// TxnRequest is one inbound FSPIOP transaction request (request-to-pay)
// — the mojaloop_txn_request row.
type TxnRequest struct {
	TenantID     string     `json:"tenant_id"`
	TxnRequestID string     `json:"txn_request_id"`
	State        TxnState   `json:"state"`
	RSAPIN       string     `json:"rsa_pin"`      // the member RSA asked to pay (payer)
	Counterparty string     `json:"counterparty"` // the requesting counterparty MSISDN (payee)
	Amount       money.Kobo `json:"amount_kobo"`
	Currency     string     `json:"currency"`
	// TransferID links the outbound payout created on approval; the
	// payout itself is a regular OUT transfer on mojaloop_transfer.
	TransferID string `json:"transfer_id,omitempty"`
	// ContentHash pins the replay contract (never on the wire).
	ContentHash string    `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// TxnRequestInput is the inbound FSPIOP POST /transactionRequests body
// (trimmed).
type TxnRequestInput struct {
	TxnRequestID string     `json:"transactionRequestId"`
	PayerRSA     string     `json:"payer_rsa"`    // our member asked to pay (payer)
	PayeeMSISDN  string     `json:"payee_msisdn"` // the counterparty requesting payment
	Amount       money.Kobo `json:"amount_kobo"`
	Currency     string     `json:"currency"`
}

// txnFingerprint derives the deterministic replay hash for a request.
// Wave 31: append through the pooled scratch (same byte layout as the
// Wave-20 fmt.Fprintf format) — ~3 allocs instead of 9.
func txnFingerprint(in TxnRequestInput) string {
	scratch := fingerprintPool.Get().(*[]byte)
	buf := (*scratch)[:0]
	buf = append(buf, in.TxnRequestID...)
	buf = append(buf, '|')
	buf = append(buf, in.PayerRSA...)
	buf = append(buf, '|')
	buf = append(buf, in.PayeeMSISDN...)
	buf = append(buf, '|')
	buf = strconv.AppendInt(buf, int64(in.Amount), 10)
	buf = append(buf, '|')
	buf = append(buf, in.Currency...)
	sum := sha256.Sum256(buf)
	*scratch = buf
	fingerprintPool.Put(scratch)
	return hex.EncodeToString(sum[:])
}

// TransactionRequest records an inbound request-to-pay. Validates the
// payer RSA (our member) resolves ACTIVE — fail-closed otherwise.
// IDEMPOTENT by txnRequestId: identical replay → DUPLICATE; different
// content → ErrBulkConflict (409).
func (e *Engine) TransactionRequest(ctx context.Context, tenant string, in TxnRequestInput) (TxnRequest, Result, error) {
	if in.TxnRequestID == "" {
		return TxnRequest{}, "", fmt.Errorf("%w: transactionRequestId required", ErrInvalidAmount)
	}
	if in.Currency != "NGN" {
		return TxnRequest{}, "", fmt.Errorf("%w: %s", ErrUnsupportedCurrency, in.Currency)
	}
	if in.Amount <= 0 {
		return TxnRequest{}, "", ErrInvalidAmount
	}
	hash := txnFingerprint(in)
	if tr, ok := e.getTxn(tenant, in.TxnRequestID); ok {
		if tr.ContentHash == hash {
			return tr, ResultDuplicate, nil
		}
		return TxnRequest{}, "", fmt.Errorf("%w: transactionRequestId %s already recorded with different content",
			ErrBulkConflict, in.TxnRequestID)
	}
	// The member being asked to pay must hold an ACTIVE RSA — a request
	// against an unknown party fails closed (FSPIOP 3204).
	if e.resolver == nil {
		return TxnRequest{}, "", fmt.Errorf("%w: party resolver seam not wired", ErrPartyNotFound)
	}
	party, err := e.resolver.ResolveRSA(ctx, tenant, in.PayerRSA)
	if err != nil {
		return TxnRequest{}, "", err
	}
	if !party.Active {
		return TxnRequest{}, "", fmt.Errorf("%w: RSA %s is not ACTIVE", ErrPartyNotFound, in.PayerRSA)
	}

	tr, _, _ := e.upsertTxn(tenant, in.TxnRequestID, func(r *TxnRequest) {
		*r = TxnRequest{
			TenantID: tenant, TxnRequestID: in.TxnRequestID,
			State: TxnStatePending, RSAPIN: in.PayerRSA,
			Counterparty: in.PayeeMSISDN, Amount: in.Amount, Currency: in.Currency,
			ContentHash: hash,
			CreatedAt:   time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
	})
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.txn_request_received",
		EntityType: "mojaloop_txn_request", EntityID: in.TxnRequestID,
		After: map[string]any{
			"rsa_pin": in.PayerRSA, "counterparty": in.PayeeMSISDN,
			"amount_kobo": int64(in.Amount), "currency": in.Currency,
		},
	})
	e.publish(events.TopicMojaloopTxnRequestReceived, tenant, in.TxnRequestID, map[string]any{
		"txn_request_id": in.TxnRequestID, "rsa_pin": in.PayerRSA,
		"counterparty": in.PayeeMSISDN, "amount_kobo": int64(in.Amount),
	})
	return tr, ResultApplied, nil
}

// GetTxnRequest returns one request (copy); found=false when absent.
func (e *Engine) GetTxnRequest(ctx context.Context, tenant, txnRequestID string) (TxnRequest, bool, error) {
	tr, ok := e.getTxn(tenant, txnRequestID)
	return tr, ok, nil
}

// ListTxnRequests returns the tenant's transaction requests (copies),
// filtered to one RSA when rsaPIN is non-empty (member self-service);
// empty lists all (staff).
func (e *Engine) ListTxnRequests(ctx context.Context, tenant, rsaPIN string) []TxnRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]TxnRequest, 0, len(e.txnRequests[tenant]))
	for _, tr := range e.txnRequests[tenant] {
		if rsaPIN == "" || tr.RSAPIN == rsaPIN {
			out = append(out, *tr)
		}
	}
	return out
}

// ApproveTxnRequest converts a PENDING request into an OUTBOUND PAYOUT
// through the existing payer path (Payout: reserve → hub call; the
// per-transfer fulfil callback settles or reverses). The payout runs
// FIRST: if the hub is unreachable the reserve is reversed and the
// request STAYS PENDING (nothing strands, the member can retry). On
// success the request transitions PENDING→APPROVED (terminal, WORM)
// with the payout's transferId linked. IDEMPOTENT: approving an
// already-APPROVED request is ResultDuplicate with the linked transfer;
// approving a DECLINED request fails closed (terminal).
func (e *Engine) ApproveTxnRequest(ctx context.Context, tenant, txnRequestID string) (TxnRequest, Transfer, Result, error) {
	tr, ok := e.getTxn(tenant, txnRequestID)
	if !ok {
		return TxnRequest{}, Transfer{}, "", fmt.Errorf("%w: %s", ErrTxnRequestNotFound, txnRequestID)
	}
	switch tr.State {
	case TxnStateApproved:
		payout, found := e.get(tenant, tr.TransferID)
		if !found {
			return TxnRequest{}, Transfer{}, "", fmt.Errorf("%w: approved request %s payout %s unknown",
				ErrTransferNotFound, txnRequestID, tr.TransferID)
		}
		return tr, payout, ResultDuplicate, nil
	case TxnStateDeclined:
		return TxnRequest{}, Transfer{}, "", fmt.Errorf("%w: %s is terminal (DECLINED)", ErrIllegalTransition, txnRequestID)
	}

	payout, err := e.Payout(ctx, tenant, tr.RSAPIN, tr.Amount, tr.Counterparty)
	if err != nil {
		return TxnRequest{}, Transfer{}, "", err
	}
	tr, err = e.txnTransition(tenant, txnRequestID, TxnStatePending, TxnStateApproved, payout.TransferID)
	if err != nil {
		return TxnRequest{}, Transfer{}, "", err
	}
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.txn_request_approved",
		EntityType: "mojaloop_txn_request", EntityID: txnRequestID,
		After: map[string]any{
			"rsa_pin": tr.RSAPIN, "counterparty": tr.Counterparty,
			"amount_kobo": int64(tr.Amount), "transfer_id": payout.TransferID,
			"ledger_ref": payout.LedgerRef(),
		},
	})
	e.publish(events.TopicMojaloopTxnRequestApproved, tenant, txnRequestID, map[string]any{
		"txn_request_id": txnRequestID, "transfer_id": payout.TransferID,
		"rsa_pin": tr.RSAPIN, "amount_kobo": int64(tr.Amount),
	})
	return tr, payout, ResultApplied, nil
}

// DeclineTxnRequest marks a PENDING request DECLINED — terminal, WORM.
// IDEMPOTENT: declining an already-DECLINED request is ResultDuplicate;
// declining an APPROVED request fails closed (terminal).
func (e *Engine) DeclineTxnRequest(ctx context.Context, tenant, txnRequestID string) (TxnRequest, Result, error) {
	tr, ok := e.getTxn(tenant, txnRequestID)
	if !ok {
		return TxnRequest{}, "", fmt.Errorf("%w: %s", ErrTxnRequestNotFound, txnRequestID)
	}
	switch tr.State {
	case TxnStateDeclined:
		return tr, ResultDuplicate, nil
	case TxnStateApproved:
		return TxnRequest{}, "", fmt.Errorf("%w: %s is terminal (APPROVED)", ErrIllegalTransition, txnRequestID)
	}
	tr, err := e.txnTransition(tenant, txnRequestID, TxnStatePending, TxnStateDeclined, "")
	if err != nil {
		return TxnRequest{}, "", err
	}
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.txn_request_declined",
		EntityType: "mojaloop_txn_request", EntityID: txnRequestID,
		After: map[string]any{"rsa_pin": tr.RSAPIN, "amount_kobo": int64(tr.Amount)},
	})
	e.publish(events.TopicMojaloopTxnRequestDeclined, tenant, txnRequestID, map[string]any{
		"txn_request_id": txnRequestID, "rsa_pin": tr.RSAPIN,
		"amount_kobo": int64(tr.Amount),
	})
	return tr, ResultApplied, nil
}

// getTxn is the lock-guarded request-map read.
func (e *Engine) getTxn(tenant, txnRequestID string) (TxnRequest, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.txnRequests[tenant]; m != nil {
		if tr, ok := m[txnRequestID]; ok {
			return *tr, true
		}
	}
	return TxnRequest{}, false
}

// upsertTxn mutates-or-creates the in-memory request record under lock
// and writes through. The returned TxnRequest is a copy.
func (e *Engine) upsertTxn(tenant, txnRequestID string, mutate func(*TxnRequest)) (TxnRequest, bool, error) {
	e.mu.Lock()
	m := e.txnRequests[tenant]
	if m == nil {
		m = map[string]*TxnRequest{}
		e.txnRequests[tenant] = m
	}
	tr, ok := m[txnRequestID]
	if !ok {
		tr = &TxnRequest{}
		m[txnRequestID] = tr
	}
	mutate(tr)
	cp := *tr
	e.mu.Unlock()
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.TxnUpsert(context.Background(), cp); err != nil {
			persist.OnError(fmt.Errorf("mojaloop: txn-request write-through %s: %w", txnRequestID, err))
		}
	}
	return cp, ok, nil
}

// txnTransition applies a legal request transition in memory and at the
// repo; terminal requests are WORM-frozen (fail closed).
func (e *Engine) txnTransition(tenant, txnRequestID string, from, to TxnState, transferID string) (TxnRequest, error) {
	e.mu.Lock()
	m := e.txnRequests[tenant]
	tr, ok := m[txnRequestID]
	if !ok {
		e.mu.Unlock()
		return TxnRequest{}, fmt.Errorf("%w: %s", ErrTxnRequestNotFound, txnRequestID)
	}
	if tr.State == to {
		cp := *tr
		e.mu.Unlock()
		return cp, nil
	}
	if tr.State.Terminal() {
		cp := *tr
		e.mu.Unlock()
		return cp, fmt.Errorf("%w: %s is terminal (%s)", ErrIllegalTransition, txnRequestID, cp.State)
	}
	if tr.State != from {
		cp := *tr
		e.mu.Unlock()
		return cp, fmt.Errorf("%w: %s %s→%s", ErrIllegalTransition, txnRequestID, cp.State, to)
	}
	tr.State = to
	if transferID != "" {
		tr.TransferID = transferID
	}
	tr.UpdatedAt = time.Now().UTC()
	cp := *tr
	e.mu.Unlock()
	if repo := e.repoSnapshot(); repo != nil {
		// Guarded upsert (never resurrects a terminal row) — carries the
		// new state AND the linked transfer_id on approval.
		if err := repo.TxnUpsert(context.Background(), cp); err != nil {
			persist.OnError(fmt.Errorf("mojaloop: txn-request mark state %s %s→%s: %w", txnRequestID, from, to, err))
		}
	}
	return cp, nil
}

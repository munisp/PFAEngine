package mojaloop

// ops.go — the engine's money paths and state machine. See mojaloop.go
// for the package posture (fail-closed, idempotent, backend-routed).

import (
	"context"
	"fmt"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// LookupParty resolves an FSPIOP party identifier (MSISDN / BUSINESS /
// PERSONAL) onto an ACTIVE RSA via the member-registry seam.
// FAIL-CLOSED: any resolver miss is ErrPartyNotFound (handlers map it
// to 404 + FSPIOP 3204), and an inactive RSA never resolves.
func (e *Engine) LookupParty(ctx context.Context, tenant, idType, idValue string) (Party, error) {
	if e.resolver == nil {
		return Party{}, fmt.Errorf("%w: party resolver seam not wired", ErrPartyNotFound)
	}
	p, err := e.resolver.ResolveParty(ctx, tenant, idType, idValue)
	if err != nil {
		return Party{}, err
	}
	if !p.Active {
		return Party{}, fmt.Errorf("%w: %s %s has no ACTIVE RSA", ErrPartyNotFound, idType, idValue)
	}
	return p, nil
}

// Quote validates and prices one FSPIOP quote request. NGN only
// (fail-closed ErrUnsupportedCurrency) and positive integer kobo
// (ErrInvalidAmount). The fee is zero: this DFSP charges no payee fee
// (documented in docs/MOJALOOP.md — pricing lives in internal/pricing,
// not on the settlement rail).
func (e *Engine) Quote(ctx context.Context, tenant string, q QuoteRequest) (Quote, error) {
	if q.Currency != "NGN" {
		return Quote{}, fmt.Errorf("%w: %s", ErrUnsupportedCurrency, q.Currency)
	}
	if q.Amount <= 0 {
		return Quote{}, ErrInvalidAmount
	}
	// The payee must resolve to an ACTIVE RSA before we quote — quoting
	// for an unknown party would let the hub commit into a dead end.
	p, err := e.LookupParty(ctx, tenant, q.PayeeIDType, q.PayeeIDValue)
	if err != nil {
		return Quote{}, err
	}
	_ = p
	quoteID := q.QuoteID
	if quoteID == "" {
		quoteID = newTransferID()
	}
	return Quote{
		QuoteID:            quoteID,
		TransferAmount:     q.Amount,
		Currency:           "NGN",
		PayeeFspFee:        0,
		PayeeFspCommission: 0,
		Expiration:         time.Now().UTC().Add(10 * time.Minute),
	}, nil
}

// validateIncoming runs the fail-closed validation half of the
// payee-side receive (currency NGN, positive kobo, fulfil/condition
// seam, payee RSA resolves ACTIVE) and pre-opens the ledger accounts.
// ReceiveBulkTransfer runs this for EVERY item before any posting so a
// batch is all-or-nothing.
func (e *Engine) validateIncoming(ctx context.Context, tenant string, in IncomingTransfer) (Party, error) {
	if in.TransferID == "" {
		return Party{}, fmt.Errorf("%w: transferId required", ErrInvalidAmount)
	}
	if in.Currency != "NGN" {
		return Party{}, fmt.Errorf("%w: %s", ErrUnsupportedCurrency, in.Currency)
	}
	if in.Amount <= 0 {
		return Party{}, ErrInvalidAmount
	}
	// Fulfil/condition seam (permissive in simulator mode; hub mode
	// requires a condition and a matching fulfilment to commit).
	if err := e.fulfiller.Verify(ctx, in.Condition, in.Fulfilment); err != nil {
		return Party{}, err
	}
	if e.resolver == nil {
		return Party{}, fmt.Errorf("%w: party resolver seam not wired", ErrPartyNotFound)
	}
	party, err := e.resolver.ResolveRSA(ctx, tenant, in.PayeeRSA)
	if err != nil {
		return Party{}, err
	}
	if !party.Active {
		return Party{}, fmt.Errorf("%w: RSA %s is not ACTIVE", ErrPartyNotFound, in.PayeeRSA)
	}
	if err := e.OpenHubAccounts(tenant); err != nil {
		return Party{}, err
	}
	if err := e.openMemberAccount(tenant, party.MemberID); err != nil {
		return Party{}, err
	}
	return party, nil
}

// commitInbound records the transfer (RECEIVED), posts Dr
// mojaloop-hub-clearing:{dfsp} / Cr member-rsa:{member} under ref
// mojaloop:in:{transferId} (journal ref-scan guarded), transitions
// RECEIVED→COMMITTED and emits audit + bus + async fraud-feature hook.
// bulkTransferID is "" for a single transfer.
func (e *Engine) commitInbound(tenant string, in IncomingTransfer, party Party, bulkTransferID string) (Transfer, error) {
	t, _, _ := e.upsert(tenant, in.TransferID, func(t *Transfer) {
		if t.TransferID == "" {
			*t = Transfer{
				TenantID: tenant, TransferID: in.TransferID,
				Direction: DirectionIn, State: StateReceived,
				RSAPIN: in.PayeeRSA, Amount: in.Amount, Currency: in.Currency,
				Counterparty: in.PayerMSISDN, Condition: in.Condition,
				Fulfil:         in.Fulfilment, // Wave 19: persisted (ilp_fulfil)
				BulkTransferID: bulkTransferID,
				CreatedAt:      time.Now().UTC(),
			}
		}
		t.UpdatedAt = time.Now().UTC()
	})
	if t.Direction != DirectionIn {
		return Transfer{}, fmt.Errorf("%w: %s already exists as %s", ErrDirection, in.TransferID, t.Direction)
	}

	ref := t.LedgerRef()
	if !e.posted(ref) {
		if _, err := e.ledger.Post(tenant, "mojaloop inbound transfer "+in.TransferID, ref, []ledger.Posting{
			{AccountID: ClearingAccount(e.cfg.DFSPID), Debit: in.Amount},
			{AccountID: MemberAccount(party.MemberID), Credit: in.Amount},
		}); err != nil {
			return Transfer{}, fmt.Errorf("mojaloop: inbound post: %w", err)
		}
		e.markPosted(ref)
	}
	t, err := e.transition(tenant, in.TransferID, StateReceived, StateCommitted)
	if err != nil {
		return Transfer{}, err
	}
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.transfer_committed",
		EntityType: "mojaloop_transfer", EntityID: in.TransferID,
		After: map[string]any{
			"direction": string(DirectionIn), "rsa_pin": t.RSAPIN,
			"amount_kobo": int64(t.Amount), "currency": t.Currency,
			"counterparty": t.Counterparty, "ledger_ref": ref,
			"bulk_transfer_id": bulkTransferID,
		},
	})
	e.publish(events.TopicMojaloopTransferCommitted, tenant, in.TransferID, map[string]any{
		"transfer_id": in.TransferID, "direction": string(DirectionIn),
		"rsa_pin": t.RSAPIN, "amount_kobo": int64(t.Amount), "ledger_ref": ref,
		"bulk_transfer_id": bulkTransferID,
	})
	e.emitFeature(FeatureEvent{
		TenantID: tenant, MemberID: party.MemberID, TransferID: in.TransferID,
		Direction: DirectionIn, Channel: "MOJALOOP", Amount: in.Amount, At: time.Now().UTC(),
	})
	return t, nil
}

// ReceiveTransfer is the payee-side money path (POST /transfers from
// the hub). IDEMPOTENT by transferId: a replay returns the stored
// transfer with ResultDuplicate and NEVER double-posts.
//
// Flow: validate currency/amount → resolve payee RSA (fail-closed) →
// validate the fulfil/condition seam (simulator mode permissive,
// documented) → record RECEIVED → post Dr mojaloop-hub-clearing:{dfsp}
// / Cr member-rsa:{member} under ref mojaloop:in:{transferId} →
// transition RECEIVED→COMMITTED → audit + bus
// (mojaloop.transfer.committed) + async fraud-feature hook.
func (e *Engine) ReceiveTransfer(ctx context.Context, tenant string, in IncomingTransfer) (Transfer, Result, error) {
	if in.TransferID == "" {
		return Transfer{}, "", fmt.Errorf("%w: transferId required", ErrInvalidAmount)
	}
	if in.Currency != "NGN" {
		return Transfer{}, "", fmt.Errorf("%w: %s", ErrUnsupportedCurrency, in.Currency)
	}
	if in.Amount <= 0 {
		return Transfer{}, "", ErrInvalidAmount
	}
	// Replay short-circuit: a COMMITTED record is the idempotency hit.
	if t, ok := e.get(tenant, in.TransferID); ok {
		if t.State != StateReceived {
			return t, ResultDuplicate, nil
		}
	}
	party, err := e.validateIncoming(ctx, tenant, in)
	if err != nil {
		return Transfer{}, "", err
	}
	t, err := e.commitInbound(tenant, in, party, "")
	if err != nil {
		return Transfer{}, "", err
	}
	return t, ResultApplied, nil
}

// Payout is the payer-side reserve path (staff benefit payout):
// Dr member-rsa:{member} / Cr mojaloop-hub-payable:{dfsp} under ref
// mojaloop:out:{transferId}, state RESERVED, then POST /transfers to
// the hub client. FAIL-CLOSED when the hub is unreachable: the reserve
// is reversed immediately (Dr hub-payable / Cr member-rsa under ref
// mojaloop:out:{id}:reversal, RESERVED→ABORTED→REVERSED) so reserved
// kobo never strands.
func (e *Engine) Payout(ctx context.Context, tenant, rsaPIN string, amount money.Kobo, counterpartyMSISDN string) (Transfer, error) {
	if amount <= 0 {
		return Transfer{}, ErrInvalidAmount
	}
	if e.resolver == nil {
		return Transfer{}, fmt.Errorf("%w: party resolver seam not wired", ErrPartyNotFound)
	}
	party, err := e.resolver.ResolveRSA(ctx, tenant, rsaPIN)
	if err != nil {
		return Transfer{}, err
	}
	if !party.Active {
		return Transfer{}, fmt.Errorf("%w: RSA %s is not ACTIVE", ErrPartyNotFound, rsaPIN)
	}
	if err := e.OpenHubAccounts(tenant); err != nil {
		return Transfer{}, err
	}
	if err := e.openMemberAccount(tenant, party.MemberID); err != nil {
		return Transfer{}, err
	}
	id := newTransferID()
	ref := "mojaloop:out:" + id
	if _, err := e.ledger.Post(tenant, "mojaloop payout reserve "+id, ref, []ledger.Posting{
		{AccountID: MemberAccount(party.MemberID), Debit: amount},
		{AccountID: PayableAccount(e.cfg.DFSPID), Credit: amount},
	}); err != nil {
		return Transfer{}, fmt.Errorf("mojaloop: reserve post: %w", err)
	}
	e.markPosted(ref)
	t, _, _ := e.upsert(tenant, id, func(tr *Transfer) {
		*tr = Transfer{
			TenantID: tenant, TransferID: id,
			Direction: DirectionOut, State: StateReserved,
			RSAPIN: rsaPIN, Amount: amount, Currency: "NGN",
			Counterparty: counterpartyMSISDN,
			CreatedAt:    time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
	})
	e.writeThrough(t)

	err = e.hub.PostTransfer(ctx, TransferRequest{
		TransferID:  id,
		PayerDFSP:   e.cfg.DFSPID,
		PayeeMSISDN: counterpartyMSISDN,
		Tenant:      tenant,
		Amount:      amount,
		Currency:    "NGN",
	})
	if err != nil {
		// Fail-closed: reverse the reserve so nothing strands on
		// hub-payable, then surface the hub error to the caller.
		if revErr := e.reverseReserve(tenant, t, party.MemberID); revErr != nil {
			return Transfer{}, fmt.Errorf("mojaloop: hub unreachable (%v) AND reserve reversal failed: %w", err, revErr)
		}
		return Transfer{}, fmt.Errorf("mojaloop: hub transfer failed (reserve reversed): %w", err)
	}
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.payout_reserved",
		EntityType: "mojaloop_transfer", EntityID: id,
		After: map[string]any{
			"direction": string(DirectionOut), "rsa_pin": rsaPIN,
			"amount_kobo": int64(amount), "currency": "NGN",
			"counterparty": counterpartyMSISDN, "ledger_ref": ref,
		},
	})
	return t, nil
}

// reverseReserve posts the reserve reversal and walks RESERVED→ABORTED
// →REVERSED (best-effort state walk; the reversal posting is the
// money-critical step).
func (e *Engine) reverseReserve(tenant string, t Transfer, memberID string) error {
	revRef := "mojaloop:out:" + t.TransferID + ":reversal"
	if !e.posted(revRef) {
		if _, err := e.ledger.Post(tenant, "mojaloop payout reversal "+t.TransferID, revRef, []ledger.Posting{
			{AccountID: PayableAccount(e.cfg.DFSPID), Debit: t.Amount},
			{AccountID: MemberAccount(memberID), Credit: t.Amount},
		}); err != nil {
			return fmt.Errorf("mojaloop: reversal post: %w", err)
		}
		e.markPosted(revRef)
	}
	if _, err := e.transition(tenant, t.TransferID, StateReserved, StateAborted); err != nil {
		return err
	}
	_, err := e.transition(tenant, t.TransferID, StateAborted, StateReversed)
	return err
}

// FulfilCallback applies the hub's PUT /transfers/{id} callback for an
// OUTBOUND transfer. IDEMPOTENT: a replay against the terminal state is
// ResultDuplicate with no posting.
//
//   - COMMITTED → SETTLED: validates the fulfilment against the
//     recorded condition (hub mode; permissive in simulator mode), then
//     Dr mojaloop-hub-payable:{dfsp} / Cr mojaloop-hub-clearing:{dfsp}
//     under ref mojaloop:out:{id}:settle.
//   - ABORTED → REVERSED: Dr mojaloop-hub-payable:{dfsp} / Cr
//     member-rsa:{member} under ref mojaloop:out:{id}:reversal.
func (e *Engine) FulfilCallback(ctx context.Context, tenant, transferID, fulfil string) (Transfer, Result, error) {
	t, ok := e.get(tenant, transferID)
	if !ok {
		return Transfer{}, "", fmt.Errorf("%w: %s", ErrTransferNotFound, transferID)
	}
	if t.Direction != DirectionOut {
		return Transfer{}, "", fmt.Errorf("%w: %s is %s", ErrDirection, transferID, t.Direction)
	}
	switch t.State {
	case StateSettled, StateReversed:
		return t, ResultDuplicate, nil
	case StateCommitted:
		// Hub mode verifies the fulfil against the PERSISTED condition
		// (Wave 19): t comes from the engine map, which Restore
		// rehydrated from ilp_condition — so a settle after a restart
		// checks the same condition recorded at creation. Legacy rows
		// (pre-0038 NULL) fall back to the in-memory condition (see
		// Restore).
		if err := e.fulfiller.Verify(ctx, t.Condition, fulfil); err != nil {
			return Transfer{}, "", err
		}
		// Record the fulfilment BEFORE the terminal transition: the
		// repo's guarded Upsert never mutates terminal rows, so the
		// write-through must land while the row is still COMMITTED.
		t, _, _ = e.upsert(tenant, transferID, func(tr *Transfer) {
			tr.Fulfil = fulfil
			tr.UpdatedAt = time.Now().UTC()
		})
		settleRef := "mojaloop:out:" + transferID + ":settle"
		if !e.posted(settleRef) {
			if _, err := e.ledger.Post(tenant, "mojaloop payout settle "+transferID, settleRef, []ledger.Posting{
				{AccountID: PayableAccount(e.cfg.DFSPID), Debit: t.Amount},
				{AccountID: ClearingAccount(e.cfg.DFSPID), Credit: t.Amount},
			}); err != nil {
				return Transfer{}, "", fmt.Errorf("mojaloop: settle post: %w", err)
			}
			e.markPosted(settleRef)
		}
		t, err := e.transition(tenant, transferID, StateCommitted, StateSettled)
		if err != nil {
			return Transfer{}, "", err
		}
		e.audit(AuditEvent{
			TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.transfer_settled",
			EntityType: "mojaloop_transfer", EntityID: transferID,
			After: map[string]any{"amount_kobo": int64(t.Amount), "ledger_ref": settleRef},
		})
		e.publish(events.TopicMojaloopTransferSettled, tenant, transferID, map[string]any{
			"transfer_id": transferID, "amount_kobo": int64(t.Amount), "ledger_ref": settleRef,
		})
		return t, ResultApplied, nil
	case StateAborted:
		party, err := e.resolver.ResolveRSA(ctx, tenant, t.RSAPIN)
		if err != nil {
			return Transfer{}, "", err
		}
		revRef := "mojaloop:out:" + transferID + ":reversal"
		if !e.posted(revRef) {
			if _, err := e.ledger.Post(tenant, "mojaloop payout reversal "+transferID, revRef, []ledger.Posting{
				{AccountID: PayableAccount(e.cfg.DFSPID), Debit: t.Amount},
				{AccountID: MemberAccount(party.MemberID), Credit: t.Amount},
			}); err != nil {
				return Transfer{}, "", fmt.Errorf("mojaloop: reversal post: %w", err)
			}
			e.markPosted(revRef)
		}
		t, err := e.transition(tenant, transferID, StateAborted, StateReversed)
		if err != nil {
			return Transfer{}, "", err
		}
		e.audit(AuditEvent{
			TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.transfer_reversed",
			EntityType: "mojaloop_transfer", EntityID: transferID,
			After: map[string]any{"amount_kobo": int64(t.Amount), "ledger_ref": revRef},
		})
		e.publish(events.TopicMojaloopTransferReversed, tenant, transferID, map[string]any{
			"transfer_id": transferID, "amount_kobo": int64(t.Amount), "ledger_ref": revRef,
		})
		return t, ResultApplied, nil
	default:
		return Transfer{}, "", fmt.Errorf("%w: fulfil callback against %s", ErrIllegalTransition, t.State)
	}
}

// MarkState applies a hub-observed transition that carries no posting
// (RESERVED→COMMITTED on hub accept, *→ABORTED on hub abort).
// Idempotent: already in the target state returns the record unchanged.
func (e *Engine) MarkState(ctx context.Context, tenant, transferID string, to State) (Transfer, error) {
	t, ok := e.get(tenant, transferID)
	if !ok {
		return Transfer{}, fmt.Errorf("%w: %s", ErrTransferNotFound, transferID)
	}
	if t.State == to {
		return t, nil
	}
	return e.transition(tenant, transferID, t.State, to)
}

// Get returns one transfer (copy); found=false when absent.
func (e *Engine) Get(ctx context.Context, tenant, transferID string) (Transfer, bool, error) {
	t, ok := e.get(tenant, transferID)
	return t, ok, nil
}

// ListByTenant returns the tenant's transfers (copies), oldest first.
func (e *Engine) ListByTenant(ctx context.Context, tenant string) []Transfer {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Transfer, 0, len(e.transfers[tenant]))
	for _, t := range e.transfers[tenant] {
		out = append(out, *t)
	}
	return out
}

// get is the lock-guarded map read.
func (e *Engine) get(tenant, transferID string) (Transfer, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.transfers[tenant]; m != nil {
		if t, ok := m[transferID]; ok {
			return *t, true
		}
	}
	return Transfer{}, false
}

// upsert mutates-or-creates the in-memory record under lock and writes
// through. The returned Transfer is a copy.
func (e *Engine) upsert(tenant, transferID string, mutate func(*Transfer)) (Transfer, bool, error) {
	e.mu.Lock()
	m := e.transfers[tenant]
	if m == nil {
		m = map[string]*Transfer{}
		e.transfers[tenant] = m
	}
	t, ok := m[transferID]
	if !ok {
		t = &Transfer{}
		m[transferID] = t
	}
	mutate(t)
	cp := *t
	e.mu.Unlock()
	e.writeThrough(cp)
	return cp, ok, nil
}

// transition applies a legal state transition in memory and at the repo
// (UPDATE ... WHERE state = from — a replay is a DB no-op), then writes
// through. Illegal transitions fail closed.
func (e *Engine) transition(tenant, transferID string, from, to State) (Transfer, error) {
	e.mu.Lock()
	m := e.transfers[tenant]
	t, ok := m[transferID]
	if !ok {
		e.mu.Unlock()
		return Transfer{}, fmt.Errorf("%w: %s", ErrTransferNotFound, transferID)
	}
	if t.State == to {
		cp := *t
		e.mu.Unlock()
		return cp, nil
	}
	if t.State.Terminal() {
		cp := *t
		e.mu.Unlock()
		return cp, fmt.Errorf("%w: %s is terminal (%s)", ErrIllegalTransition, transferID, cp.State)
	}
	if t.State != from || !legal(t.State, to) {
		cp := *t
		e.mu.Unlock()
		return cp, fmt.Errorf("%w: %s %s→%s", ErrIllegalTransition, transferID, cp.State, to)
	}
	t.State = to
	t.UpdatedAt = time.Now().UTC()
	cp := *t
	e.mu.Unlock()
	if repo := e.repoSnapshot(); repo != nil {
		if _, err := repo.MarkState(context.Background(), tenant, transferID, []State{from}, to); err != nil {
			// Write-through is best-effort (persist.OnError style); the
			// WORM trigger is the last line of defence.
			persist.OnError(fmt.Errorf("mojaloop: mark state %s %s→%s: %w", transferID, from, to, err))
		}
	}
	return cp, nil
}

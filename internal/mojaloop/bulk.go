package mojaloop

// bulk.go — Wave 20: FSPIOP /bulkTransfers (docs/MOJALOOP.md).
//
// A bulk transfer is a batch of individual transfers sharing one
// bulkTransferId. The batch is ALL-OR-NOTHING on validation: every
// item is validated (currency NGN, amount > 0, payee RSA resolvable,
// fulfil/condition seam, duplicate/conflict checks) BEFORE the first
// posting — a single bad item means nothing posts.
//
// Money semantics deliberately reuse the single-transfer paths: each
// batch item posts Dr mojaloop-hub-clearing:{dfsp} / Cr
// member-rsa:{member} under ref mojaloop:in:{transferId} (receive) and
// Dr member-rsa:{member} / Cr mojaloop-hub-payable:{dfsp} under ref
// mojaloop:out:{transferId} (payout reserve) — the SAME refs, the SAME
// journal ref-scan replay guards. The bulkTransferId is protocol state
// (mojaloop_transfer.bulk_transfer_id + mojaloop_bulk), never a money
// path.
//
// Idempotency (bulkTransferId is the anchor):
//   - a replayed bulk with IDENTICAL content is ResultDuplicate and
//     never re-posts;
//   - a replayed bulkTransferId with DIFFERENT content is
//     ErrBulkConflict (409);
//   - an item transferId already posted individually (or by another
//     batch) is ErrBulkConflict (409) — the individual-vs-bulk
//     conflict check;
//   - per-item results are reported back as FSPIOP
//     individualTransferResults.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// BulkState is the batch lifecycle (db/migrations/0039_mojaloop_bulk.sql).
type BulkState string

const (
	BulkStateReceived  BulkState = "RECEIVED"  // batch recorded, postings in flight
	BulkStateCommitted BulkState = "COMMITTED" // terminal: all items posted (IN) / handed to hub (OUT)
)

// Terminal marks the batch's money-final state — WORM-frozen at the DB
// layer (trigger reject_mojaloop_bulk_terminal_mutation).
func (s BulkState) Terminal() bool { return s == BulkStateCommitted }

// BulkRecord is the durable batch anchor (the mojaloop_bulk row).
// ContentHash pins the replay contract: identical content = duplicate,
// different content = conflict.
type BulkRecord struct {
	TenantID       string    `json:"tenant_id"`
	BulkTransferID string    `json:"bulk_transfer_id"`
	Direction      Direction `json:"direction"`
	State          BulkState `json:"state"`
	ItemCount      int       `json:"item_count"`
	ContentHash    string    `json:"-"` // replay contract (never on the wire)
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// BulkTransfer is the inbound FSPIOP POST /bulkTransfers body (trimmed).
type BulkTransfer struct {
	BulkTransferID string             `json:"bulkTransferId"`
	Items          []IncomingTransfer `json:"-"` // parsed from individualTransfers by the route layer
}

// BulkItemResult is one FSPIOP individualTransferResult.
type BulkItemResult struct {
	TransferID string   `json:"transferId"`
	Result     Result   `json:"result"`
	Transfer   Transfer `json:"transfer"`
}

// PayoutRequest is one item of a bulk payout (staff batch).
type PayoutRequest struct {
	RSAPIN             string     `json:"rsa_pin"`
	Amount             money.Kobo `json:"amount_kobo"`
	CounterpartyMSISDN string     `json:"counterparty_msisdn"`
}

// fingerprintPool recycles the scratch buffers the content-hash
// builders append through (Wave 31): appending strings into one
// reused []byte avoids a per-field []byte(string) conversion alloc —
// the whole batch hashes with ~3 allocs regardless of item count
// (was ~5 per item with fmt.Fprintf).
var fingerprintPool = sync.Pool{New: func() any { b := make([]byte, 0, 4096); return &b }}

// bulkFingerprint derives the deterministic content hash for a receive
// batch: the ordered per-item fingerprint. Replays with identical
// content re-derive the same hash. The byte layout is unchanged from
// the Wave-20 format ("%s|%s|%s|%d|%s;" per item) so stored replay
// hashes still match across the upgrade.
func bulkFingerprint(items []IncomingTransfer) string {
	scratch := fingerprintPool.Get().(*[]byte)
	buf := (*scratch)[:0]
	for _, in := range items {
		buf = append(buf, in.TransferID...)
		buf = append(buf, '|')
		buf = append(buf, in.PayeeRSA...)
		buf = append(buf, '|')
		buf = append(buf, in.PayerMSISDN...)
		buf = append(buf, '|')
		buf = strconv.AppendInt(buf, int64(in.Amount), 10)
		buf = append(buf, '|')
		buf = append(buf, in.Currency...)
		buf = append(buf, ';')
	}
	sum := sha256.Sum256(buf)
	*scratch = buf
	fingerprintPool.Put(scratch)
	return hex.EncodeToString(sum[:])
}

// ReceiveBulkTransfer is the payee-side batch money path (POST
// /bulkTransfers from the hub). ALL-OR-NOTHING: every item validates
// before the first posting; any failure posts NOTHING. IDEMPOTENT by
// bulkTransferId (identical replay → DUPLICATE; different content →
// ErrBulkConflict 409; an item transferId already known individually →
// ErrBulkConflict 409).
func (e *Engine) ReceiveBulkTransfer(ctx context.Context, tenant string, bulk BulkTransfer) (BulkRecord, []BulkItemResult, Result, error) {
	if bulk.BulkTransferID == "" {
		return BulkRecord{}, nil, "", fmt.Errorf("%w: bulkTransferId required", ErrInvalidAmount)
	}
	if len(bulk.Items) == 0 {
		return BulkRecord{}, nil, "", fmt.Errorf("%w: bulk transfer must carry at least one item", ErrInvalidAmount)
	}
	hash := bulkFingerprint(bulk.Items)

	// Batch-level replay / conflict: bulkTransferId is the anchor.
	if b, ok := e.getBulk(tenant, bulk.BulkTransferID); ok {
		if b.ContentHash == hash {
			// Identical replay: report the per-item results WITHOUT
			// re-posting (item records may be missing only if the
			// process restarted mid-batch — then the DB-wins restore
			// has them; a missing item here is treated as conflict).
			results := make([]BulkItemResult, 0, len(bulk.Items))
			for _, in := range bulk.Items {
				t, found := e.get(tenant, in.TransferID)
				if !found {
					return BulkRecord{}, nil, "", fmt.Errorf("%w: bulk %s committed but item %s is unknown",
						ErrBulkConflict, bulk.BulkTransferID, in.TransferID)
				}
				results = append(results, BulkItemResult{TransferID: in.TransferID, Result: ResultDuplicate, Transfer: t})
			}
			return b, results, ResultDuplicate, nil
		}
		return BulkRecord{}, nil, "", fmt.Errorf("%w: bulkTransferId %s already recorded with different content",
			ErrBulkConflict, bulk.BulkTransferID)
	}

	// Individual-vs-bulk conflict: an item transferId already posted
	// individually (or by another batch) must never re-post.
	for _, in := range bulk.Items {
		if _, ok := e.get(tenant, in.TransferID); ok {
			return BulkRecord{}, nil, "", fmt.Errorf("%w: transfer %s already exists outside bulk %s",
				ErrBulkConflict, in.TransferID, bulk.BulkTransferID)
		}
	}

	// ALL-OR-NOTHING validation: every item validated BEFORE the first
	// posting. A single bad item fails the whole batch with nothing
	// posted.
	parties := make([]Party, len(bulk.Items))
	for i, in := range bulk.Items {
		party, err := e.validateIncoming(ctx, tenant, in)
		if err != nil {
			return BulkRecord{}, nil, "", fmt.Errorf("bulk %s item %s: %w", bulk.BulkTransferID, in.TransferID, err)
		}
		parties[i] = party
	}

	// Record the batch, then post each item through the SAME ledger
	// path as ReceiveTransfer (ref mojaloop:in:{transferId}).
	b, _, _ := e.upsertBulk(tenant, bulk.BulkTransferID, func(br *BulkRecord) {
		*br = BulkRecord{
			TenantID: tenant, BulkTransferID: bulk.BulkTransferID,
			Direction: DirectionIn, State: BulkStateReceived,
			ItemCount: len(bulk.Items), ContentHash: hash,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
	})
	results := make([]BulkItemResult, 0, len(bulk.Items))
	for i, in := range bulk.Items {
		t, err := e.commitInbound(tenant, in, parties[i], bulk.BulkTransferID)
		if err != nil {
			return BulkRecord{}, nil, "", fmt.Errorf("bulk %s item %s: %w", bulk.BulkTransferID, in.TransferID, err)
		}
		results = append(results, BulkItemResult{TransferID: in.TransferID, Result: ResultApplied, Transfer: t})
	}
	b, err := e.bulkTransition(tenant, bulk.BulkTransferID, BulkStateReceived, BulkStateCommitted)
	if err != nil {
		return BulkRecord{}, nil, "", err
	}
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.bulk_committed",
		EntityType: "mojaloop_bulk", EntityID: bulk.BulkTransferID,
		After: map[string]any{
			"direction": string(DirectionIn), "item_count": len(bulk.Items),
		},
	})
	e.publish(events.TopicMojaloopBulkCommitted, tenant, bulk.BulkTransferID, map[string]any{
		"bulk_transfer_id": bulk.BulkTransferID, "direction": string(DirectionIn),
		"item_count": len(bulk.Items),
	})
	return b, results, ResultApplied, nil
}

// BulkPayout is the payer-side batch reserve path: validates every
// item, reserves each (Dr member-rsa:{member} / Cr
// mojaloop-hub-payable:{dfsp} under ref mojaloop:out:{transferId},
// state RESERVED), then makes ONE hub call. FAIL-CLOSED when the hub
// is unreachable: every reserve is reversed immediately so kobo never
// strands. Per-item fulfil/abort arrives on the EXISTING PUT
// /transfers/{id} callback path keyed by transferId.
func (e *Engine) BulkPayout(ctx context.Context, tenant string, items []PayoutRequest) (BulkRecord, []Transfer, error) {
	if len(items) == 0 {
		return BulkRecord{}, nil, fmt.Errorf("%w: bulk payout must carry at least one item", ErrInvalidAmount)
	}
	if e.resolver == nil {
		return BulkRecord{}, nil, fmt.Errorf("%w: party resolver seam not wired", ErrPartyNotFound)
	}
	// Validate ALL items (all-or-nothing) before the first reserve.
	parties := make([]Party, len(items))
	for i, in := range items {
		if in.Amount <= 0 {
			return BulkRecord{}, nil, fmt.Errorf("bulk payout item %d: %w", i, ErrInvalidAmount)
		}
		party, err := e.resolver.ResolveRSA(ctx, tenant, in.RSAPIN)
		if err != nil {
			return BulkRecord{}, nil, fmt.Errorf("bulk payout item %d: %w", i, err)
		}
		if !party.Active {
			return BulkRecord{}, nil, fmt.Errorf("bulk payout item %d: %w: RSA %s is not ACTIVE", i, ErrPartyNotFound, in.RSAPIN)
		}
		parties[i] = party
	}
	if err := e.OpenHubAccounts(tenant); err != nil {
		return BulkRecord{}, nil, err
	}
	for _, party := range parties {
		if err := e.openMemberAccount(tenant, party.MemberID); err != nil {
			return BulkRecord{}, nil, err
		}
	}

	bulkID := newTransferID()
	b, _, _ := e.upsertBulk(tenant, bulkID, func(br *BulkRecord) {
		*br = BulkRecord{
			TenantID: tenant, BulkTransferID: bulkID,
			Direction: DirectionOut, State: BulkStateReceived,
			ItemCount: len(items),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
	})

	// Reserve every item (same ledger path as Payout, ref
	// mojaloop:out:{transferId}) — per-item fulfil/abort lands on the
	// existing callback keyed by transferId.
	transfers := make([]Transfer, 0, len(items))
	hubItems := make([]TransferRequest, 0, len(items))
	for i, in := range items {
		id := newTransferID()
		ref := "mojaloop:out:" + id
		if _, err := e.ledger.Post(tenant, "mojaloop bulk payout reserve "+id, ref, []ledger.Posting{
			{AccountID: MemberAccount(parties[i].MemberID), Debit: in.Amount},
			{AccountID: PayableAccount(e.cfg.DFSPID), Credit: in.Amount},
		}); err != nil {
			return BulkRecord{}, nil, fmt.Errorf("mojaloop: bulk reserve post %s: %w", id, err)
		}
		e.markPosted(ref)
		t, _, _ := e.upsert(tenant, id, func(tr *Transfer) {
			*tr = Transfer{
				TenantID: tenant, TransferID: id,
				Direction: DirectionOut, State: StateReserved,
				RSAPIN: in.RSAPIN, Amount: in.Amount, Currency: "NGN",
				Counterparty:   in.CounterpartyMSISDN,
				BulkTransferID: bulkID,
				CreatedAt:      time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}
		})
		e.writeThrough(t)
		transfers = append(transfers, t)
		hubItems = append(hubItems, TransferRequest{
			TransferID: id, PayerDFSP: e.cfg.DFSPID,
			PayeeMSISDN: in.CounterpartyMSISDN, Tenant: tenant,
			Amount: in.Amount, Currency: "NGN",
		})
	}

	// ONE hub call for the batch. FAIL-CLOSED: any hub error reverses
	// every reserve so nothing strands on hub-payable.
	err := e.hub.PostBulkTransfer(ctx, BulkTransferRequest{
		BulkTransferID: bulkID, Tenant: tenant, Items: hubItems,
	})
	if err != nil {
		for i, t := range transfers {
			if revErr := e.reverseReserve(tenant, t, parties[i].MemberID); revErr != nil {
				return BulkRecord{}, nil, fmt.Errorf("mojaloop: hub unreachable (%v) AND reserve reversal failed: %w", err, revErr)
			}
		}
		return BulkRecord{}, nil, fmt.Errorf("mojaloop: hub bulk transfer failed (reserves reversed): %w", err)
	}
	b, err = e.bulkTransition(tenant, bulkID, BulkStateReceived, BulkStateCommitted)
	if err != nil {
		return BulkRecord{}, nil, err
	}
	e.audit(AuditEvent{
		TenantID: tenant, Actor: "mojaloop", Action: "mojaloop.bulk_payout_reserved",
		EntityType: "mojaloop_bulk", EntityID: bulkID,
		After: map[string]any{
			"direction": string(DirectionOut), "item_count": len(items),
		},
	})
	e.publish(events.TopicMojaloopBulkCommitted, tenant, bulkID, map[string]any{
		"bulk_transfer_id": bulkID, "direction": string(DirectionOut),
		"item_count": len(items),
	})
	return b, transfers, nil
}

// BulkGet returns one batch record (copy); found=false when absent.
func (e *Engine) BulkGet(ctx context.Context, tenant, bulkTransferID string) (BulkRecord, bool, error) {
	b, ok := e.getBulk(tenant, bulkTransferID)
	return b, ok, nil
}

// getBulk is the lock-guarded batch-map read.
func (e *Engine) getBulk(tenant, bulkTransferID string) (BulkRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.bulks[tenant]; m != nil {
		if b, ok := m[bulkTransferID]; ok {
			return *b, true
		}
	}
	return BulkRecord{}, false
}

// upsertBulk mutates-or-creates the in-memory batch record under lock
// and writes through. The returned BulkRecord is a copy.
func (e *Engine) upsertBulk(tenant, bulkTransferID string, mutate func(*BulkRecord)) (BulkRecord, bool, error) {
	e.mu.Lock()
	m := e.bulks[tenant]
	if m == nil {
		m = map[string]*BulkRecord{}
		e.bulks[tenant] = m
	}
	b, ok := m[bulkTransferID]
	if !ok {
		b = &BulkRecord{}
		m[bulkTransferID] = b
	}
	mutate(b)
	cp := *b
	e.mu.Unlock()
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.BulkUpsert(context.Background(), cp); err != nil {
			persist.OnError(fmt.Errorf("mojaloop: bulk write-through %s: %w", bulkTransferID, err))
		}
	}
	return cp, ok, nil
}

// bulkTransition applies a legal batch transition in memory and at the
// repo; terminal batches are WORM-frozen.
func (e *Engine) bulkTransition(tenant, bulkTransferID string, from, to BulkState) (BulkRecord, error) {
	e.mu.Lock()
	m := e.bulks[tenant]
	b, ok := m[bulkTransferID]
	if !ok {
		e.mu.Unlock()
		return BulkRecord{}, fmt.Errorf("%w: %s", ErrTransferNotFound, bulkTransferID)
	}
	if b.State == to {
		cp := *b
		e.mu.Unlock()
		return cp, nil
	}
	if b.State.Terminal() {
		cp := *b
		e.mu.Unlock()
		return cp, fmt.Errorf("%w: bulk %s is terminal (%s)", ErrIllegalTransition, bulkTransferID, cp.State)
	}
	if b.State != from {
		cp := *b
		e.mu.Unlock()
		return cp, fmt.Errorf("%w: bulk %s %s→%s", ErrIllegalTransition, bulkTransferID, cp.State, to)
	}
	b.State = to
	b.UpdatedAt = time.Now().UTC()
	cp := *b
	e.mu.Unlock()
	if repo := e.repoSnapshot(); repo != nil {
		if _, err := repo.BulkMarkState(context.Background(), tenant, bulkTransferID, from, to); err != nil {
			persist.OnError(fmt.Errorf("mojaloop: bulk mark state %s %s→%s: %w", bulkTransferID, from, to, err))
		}
	}
	return cp, nil
}

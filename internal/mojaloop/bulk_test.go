package mojaloop_test

// Wave 20 engine tests: FSPIOP /bulkTransfers — all-or-nothing
// validation, batch idempotency, individual-vs-bulk conflict detection,
// per-item results, and the bulk payout reserve path.

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/mojaloop"
	"github.com/munisp/pfaengine/internal/money"
)

func bulkItems(ids ...string) []mojaloop.IncomingTransfer {
	out := make([]mojaloop.IncomingTransfer, 0, len(ids))
	for i, id := range ids {
		out = append(out, mojaloop.IncomingTransfer{
			TransferID: id, PayerMSISDN: "2348077777777", PayeeRSA: "PEN123",
			Amount: money.NGN(int64(100 * (i + 1))), Currency: "NGN",
			Condition: "c", Fulfilment: "f",
		})
	}
	return out
}

// TestBulkReceiveAllOrNothing: one bad item fails the WHOLE batch and
// NOTHING posts — no ledger entries, no transfer records, no batch
// record.
func TestBulkReceiveAllOrNothing(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()

	items := bulkItems("blk-1", "blk-2", "blk-3")
	items[1].Currency = "USD" // the bad item
	if _, _, _, err := eng.ReceiveBulkTransfer(ctx, "t1", mojaloop.BulkTransfer{
		BulkTransferID: "bulk-aon", Items: items,
	}); !errors.Is(err, mojaloop.ErrUnsupportedCurrency) {
		t.Fatalf("err = %v, want ErrUnsupportedCurrency", err)
	}
	if got := l.Balance(mojaloop.ClearingAccount("pfa1")); got != 0 {
		t.Fatalf("clearing balance = %v (something posted!)", got)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != 0 {
		t.Fatalf("member balance = %v (something posted!)", got)
	}
	for _, id := range []string{"blk-1", "blk-2", "blk-3"} {
		if _, ok, _ := eng.Get(ctx, "t1", id); ok {
			t.Fatalf("transfer %s recorded despite failed batch", id)
		}
	}
	if _, ok, _ := eng.BulkGet(ctx, "t1", "bulk-aon"); ok {
		t.Fatal("bulk record persisted despite failed validation")
	}
	// Bad amount is likewise all-or-nothing.
	items = bulkItems("blk-4", "blk-5")
	items[0].Amount = 0
	if _, _, _, err := eng.ReceiveBulkTransfer(ctx, "t1", mojaloop.BulkTransfer{
		BulkTransferID: "bulk-aon2", Items: items,
	}); !errors.Is(err, mojaloop.ErrInvalidAmount) {
		t.Fatalf("err = %v, want ErrInvalidAmount", err)
	}
	if got := refs(l, "mojaloop:in:"); len(got) != 0 {
		t.Fatalf("refs = %v (something posted!)", got)
	}
}

// TestBulkReceivePerItemResults: every item posts through the SAME
// ledger path as ReceiveTransfer (ref mojaloop:in:{transferId}), the
// batch record is COMMITTED, and per-item results are all APPLIED.
func TestBulkReceivePerItemResults(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()
	items := bulkItems("blk-1", "blk-2", "blk-3") // 100 + 200 + 300 naira

	b, results, res, err := eng.ReceiveBulkTransfer(ctx, "t1", mojaloop.BulkTransfer{
		BulkTransferID: "bulk-1", Items: items,
	})
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("res=%s err=%v", res, err)
	}
	if b.State != mojaloop.BulkStateCommitted || b.ItemCount != 3 {
		t.Fatalf("bulk = %+v", b)
	}
	if len(results) != 3 {
		t.Fatalf("results = %+v", results)
	}
	for i, r := range results {
		if r.Result != mojaloop.ResultApplied || r.Transfer.State != mojaloop.StateCommitted {
			t.Fatalf("result[%d] = %+v", i, r)
		}
		if r.Transfer.BulkTransferID != "bulk-1" {
			t.Fatalf("result[%d] bulk anchor = %q", i, r.Transfer.BulkTransferID)
		}
	}
	// Money: total 600 naira credited once.
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != money.NGN(600) {
		t.Fatalf("member balance = %v", got)
	}
	if got := l.Balance(mojaloop.ClearingAccount("pfa1")); got != money.NGN(600) {
		t.Fatalf("clearing balance = %v", got)
	}
	if got := refs(l, "mojaloop:in:"); len(got) != 3 {
		t.Fatalf("refs = %v, want exactly 3", got)
	}
}

// TestBulkReceiveReplayDuplicate: an identical replay returns DUPLICATE
// per item and NEVER re-posts; a replay with different content is a
// 409-class conflict.
func TestBulkReceiveReplayDuplicate(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()
	bulk := mojaloop.BulkTransfer{BulkTransferID: "bulk-rep", Items: bulkItems("blk-1", "blk-2")}

	if _, _, res, err := eng.ReceiveBulkTransfer(ctx, "t1", bulk); err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("first res=%s err=%v", res, err)
	}
	b, results, res, err := eng.ReceiveBulkTransfer(ctx, "t1", bulk)
	if err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("replay res=%s err=%v", res, err)
	}
	if b.State != mojaloop.BulkStateCommitted {
		t.Fatalf("replay bulk state = %s", b.State)
	}
	for _, r := range results {
		if r.Result != mojaloop.ResultDuplicate {
			t.Fatalf("replay item result = %+v", r)
		}
	}
	if got := refs(l, "mojaloop:in:"); len(got) != 2 {
		t.Fatalf("refs after replay = %v (double post!)", got)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != money.NGN(300) {
		t.Fatalf("member balance after replay = %v (double post!)", got)
	}
	// Different content under the same bulkTransferId → conflict (409).
	changed := mojaloop.BulkTransfer{BulkTransferID: "bulk-rep", Items: bulkItems("blk-9")}
	if _, _, _, err := eng.ReceiveBulkTransfer(ctx, "t1", changed); !errors.Is(err, mojaloop.ErrBulkConflict) {
		t.Fatalf("conflict err = %v, want ErrBulkConflict", err)
	}
}

// TestBulkIndividualConflict: an item transferId already posted
// individually (or by another batch) is detected and rejected as a
// conflict — the batch posts NOTHING.
func TestBulkIndividualConflict(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()

	// Post one transfer individually first.
	if _, _, err := eng.ReceiveTransfer(ctx, "t1", mojaloop.IncomingTransfer{
		TransferID: "solo-1", PayeeRSA: "PEN123", Amount: money.NGN(50),
		Currency: "NGN", Condition: "c", Fulfilment: "f",
	}); err != nil {
		t.Fatal(err)
	}
	// A bulk containing the same transferId is a conflict.
	if _, _, _, err := eng.ReceiveBulkTransfer(ctx, "t1", mojaloop.BulkTransfer{
		BulkTransferID: "bulk-conf", Items: append(bulkItems("blk-new"), mojaloop.IncomingTransfer{
			TransferID: "solo-1", PayeeRSA: "PEN123", Amount: money.NGN(50),
			Currency: "NGN", Condition: "c", Fulfilment: "f",
		}),
	}); !errors.Is(err, mojaloop.ErrBulkConflict) {
		t.Fatalf("err = %v, want ErrBulkConflict", err)
	}
	// Nothing from the conflicting batch posted.
	if _, ok, _ := eng.Get(ctx, "t1", "blk-new"); ok {
		t.Fatal("blk-new recorded despite the conflict")
	}
	if got := refs(l, "mojaloop:in:"); len(got) != 1 {
		t.Fatalf("refs = %v, want only the solo posting", got)
	}
	// A second bulk replaying another bulk's item is also a conflict.
	if _, _, res, err := eng.ReceiveBulkTransfer(ctx, "t1", mojaloop.BulkTransfer{
		BulkTransferID: "bulk-ok", Items: bulkItems("blk-shared"),
	}); err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("bulk-ok res=%s err=%v", res, err)
	}
	if _, _, _, err := eng.ReceiveBulkTransfer(ctx, "t1", mojaloop.BulkTransfer{
		BulkTransferID: "bulk-other", Items: bulkItems("blk-shared"),
	}); !errors.Is(err, mojaloop.ErrBulkConflict) {
		t.Fatalf("cross-bulk err = %v, want ErrBulkConflict", err)
	}
}

// TestBulkPayoutReserveAndSettle: validates all, reserves ALL items,
// makes ONE hub call; per-item fulfil settles through the existing
// callback path.
func TestBulkPayoutReserveAndSettle(t *testing.T) {
	hub := &recordHubClient{}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()

	b, transfers, err := eng.BulkPayout(ctx, "t1", []mojaloop.PayoutRequest{
		{RSAPIN: "PEN123", Amount: money.NGN(100), CounterpartyMSISDN: "2348011111111"},
		{RSAPIN: "PEN123", Amount: money.NGN(200), CounterpartyMSISDN: "2348022222222"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.State != mojaloop.BulkStateCommitted || b.Direction != mojaloop.DirectionOut {
		t.Fatalf("bulk = %+v", b)
	}
	if len(transfers) != 2 {
		t.Fatalf("transfers = %+v", transfers)
	}
	// ONE hub call carrying both items.
	if len(hub.bulks) != 1 || len(hub.bulks[0].Items) != 2 {
		t.Fatalf("hub bulks = %+v", hub.bulks)
	}
	if hub.bulks[0].BulkTransferID != b.BulkTransferID {
		t.Fatalf("hub bulk id = %q", hub.bulks[0].BulkTransferID)
	}
	// Reserves: Dr member / Cr hub-payable under per-item refs.
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != -money.NGN(300) {
		t.Fatalf("member balance after reserve = %v", got)
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != money.NGN(300) {
		t.Fatalf("payable after reserve = %v", got)
	}
	for _, tr := range transfers {
		if tr.State != mojaloop.StateReserved || tr.BulkTransferID != b.BulkTransferID {
			t.Fatalf("transfer = %+v", tr)
		}
		// Per-item fulfil via the EXISTING callback path keyed by id.
		if _, err := eng.MarkState(ctx, "t1", tr.TransferID, mojaloop.StateCommitted); err != nil {
			t.Fatal(err)
		}
		got, res, err := eng.FulfilCallback(ctx, "t1", tr.TransferID, "ful")
		if err != nil || res != mojaloop.ResultApplied || got.State != mojaloop.StateSettled {
			t.Fatalf("fulfil res=%s state=%s err=%v", res, got.State, err)
		}
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != 0 {
		t.Fatalf("payable after settle = %v", got)
	}
	if got := l.Balance(mojaloop.ClearingAccount("pfa1")); got != -money.NGN(300) {
		t.Fatalf("clearing after settle = %v", got)
	}
}

// TestBulkPayoutAllOrNothing: one unresolvable RSA fails the whole
// batch before any reserve posts.
func TestBulkPayoutAllOrNothing(t *testing.T) {
	hub := &recordHubClient{}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()
	if _, _, err := eng.BulkPayout(ctx, "t1", []mojaloop.PayoutRequest{
		{RSAPIN: "PEN123", Amount: money.NGN(100), CounterpartyMSISDN: "2348011111111"},
		{RSAPIN: "PEN_UNKNOWN", Amount: money.NGN(50), CounterpartyMSISDN: "2348022222222"},
	}); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("err = %v, want ErrPartyNotFound", err)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != 0 {
		t.Fatalf("member balance = %v (reserve posted!)", got)
	}
	if len(hub.bulks) != 0 {
		t.Fatalf("hub called despite failed validation: %+v", hub.bulks)
	}
}

// TestBulkPayoutHubUnreachableReversesAll: fail-closed — every reserve
// is reversed when the single hub call fails.
func TestBulkPayoutHubUnreachableReversesAll(t *testing.T) {
	hub := &recordHubClient{err: errors.New("connection refused")}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()
	if _, _, err := eng.BulkPayout(ctx, "t1", []mojaloop.PayoutRequest{
		{RSAPIN: "PEN123", Amount: money.NGN(100), CounterpartyMSISDN: "2348011111111"},
		{RSAPIN: "PEN123", Amount: money.NGN(50), CounterpartyMSISDN: "2348022222222"},
	}); err == nil {
		t.Fatal("expected hub failure")
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != 0 {
		t.Fatalf("member balance = %v (reserve stranded!)", got)
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != 0 {
		t.Fatalf("payable = %v (reserve stranded!)", got)
	}
}

// TestBulkRestoreRoundTrip: batch records and their per-item transfers
// write through and rehydrate — a replayed bulk after a restart is
// still a duplicate.
func TestBulkRestoreRoundTrip(t *testing.T) {
	repo := newMemRepo()
	ctx := context.Background()
	eng1, _ := newEngine(t)
	eng1.AttachRepo(repo)
	bulk := mojaloop.BulkTransfer{BulkTransferID: "bulk-rt", Items: bulkItems("blk-rt-1", "blk-rt-2")}
	if _, _, _, err := eng1.ReceiveBulkTransfer(ctx, "t1", bulk); err != nil {
		t.Fatal(err)
	}
	// The write-through carries the batch + the anchored items.
	row := repo.rows[key("t1", "blk-rt-1")]
	if row.BulkTransferID != "bulk-rt" {
		t.Fatalf("repo row bulk anchor = %q", row.BulkTransferID)
	}

	eng2, _ := newEngine(t)
	eng2.AttachRepo(repo)
	if err := eng2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	b, results, res, err := eng2.ReceiveBulkTransfer(ctx, "t1", bulk)
	if err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("restored replay res=%s err=%v", res, err)
	}
	if b.State != mojaloop.BulkStateCommitted || len(results) != 2 {
		t.Fatalf("restored bulk = %+v results=%+v", b, results)
	}
	for _, r := range results {
		if r.Transfer.BulkTransferID != "bulk-rt" {
			t.Fatalf("restored item anchor = %q", r.Transfer.BulkTransferID)
		}
	}
}

// TestBulkSimLoopback: the default simulator wiring settles a bulk
// payout synchronously (per-item loopback callbacks).
func TestBulkSimLoopback(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()
	b, transfers, err := eng.BulkPayout(ctx, "t1", []mojaloop.PayoutRequest{
		{RSAPIN: "PEN123", Amount: money.NGN(150), CounterpartyMSISDN: "2348044444444"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.State != mojaloop.BulkStateCommitted || len(transfers) != 1 {
		t.Fatalf("bulk = %+v transfers=%+v", b, transfers)
	}
	got, ok, _ := eng.Get(ctx, "t1", transfers[0].TransferID)
	if !ok || got.State != mojaloop.StateSettled {
		t.Fatalf("loopback transfer = %+v ok=%v", got, ok)
	}
	if got := refs(l, "mojaloop:out:"+transfers[0].TransferID); len(got) != 2 {
		t.Fatalf("loopback refs = %v, want reserve + settle", got)
	}
}

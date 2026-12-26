package mojaloop_test

// Wave 20 engine tests: FSPIOP /transactionRequests (request-to-pay) —
// inbound record, member approve→payout conversion, decline terminal,
// WORM immutability and replay semantics.

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/mojaloop"
	"github.com/munisp/pfaengine/internal/money"
)

// TestTxnRequestApprovePayoutFlow: an inbound request-to-pay converts
// on approval into an OUTBOUND PAYOUT through the existing payer path;
// the simulator loopback settles it synchronously; the request is
// APPROVED (terminal) with the payout linked.
func TestTxnRequestApprovePayoutFlow(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()

	tr, res, err := eng.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
		TxnRequestID: "txn-1", PayerRSA: "PEN123",
		PayeeMSISDN: "2348011111111", Amount: money.NGN(250), Currency: "NGN",
	})
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("receive res=%s err=%v", res, err)
	}
	if tr.State != mojaloop.TxnStatePending || tr.TransferID != "" {
		t.Fatalf("request = %+v", tr)
	}
	// Idempotent receive replay (identical content) — no duplicate row.
	if _, res, err := eng.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
		TxnRequestID: "txn-1", PayerRSA: "PEN123",
		PayeeMSISDN: "2348011111111", Amount: money.NGN(250), Currency: "NGN",
	}); err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("receive replay res=%s err=%v", res, err)
	}
	// Different content under the same id → conflict (409-class).
	if _, _, err := eng.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
		TxnRequestID: "txn-1", PayerRSA: "PEN123",
		PayeeMSISDN: "2348011111111", Amount: money.NGN(999), Currency: "NGN",
	}); !errors.Is(err, mojaloop.ErrBulkConflict) {
		t.Fatalf("conflict err = %v, want ErrBulkConflict", err)
	}

	// Approve → payout reserved + (sim loopback) settled synchronously.
	tr, payout, res, err := eng.ApproveTxnRequest(ctx, "t1", "txn-1")
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("approve res=%s err=%v", res, err)
	}
	if tr.State != mojaloop.TxnStateApproved || tr.TransferID != payout.TransferID {
		t.Fatalf("approved request = %+v payout=%+v", tr, payout)
	}
	if payout.Direction != mojaloop.DirectionOut || payout.RSAPIN != "PEN123" ||
		payout.Amount != money.NGN(250) || payout.Counterparty != "2348011111111" {
		t.Fatalf("payout = %+v", payout)
	}
	// The payout went through the existing payer path: reserve + settle
	// refs (sim loopback settled it).
	if got := refs(l, "mojaloop:out:"+payout.TransferID); len(got) != 2 {
		t.Fatalf("out refs = %v, want reserve + settle", got)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != -money.NGN(250) {
		t.Fatalf("member balance = %v", got)
	}
	// Approval replay is a duplicate — NO second payout.
	tr2, payout2, res, err := eng.ApproveTxnRequest(ctx, "t1", "txn-1")
	if err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("approve replay res=%s err=%v", res, err)
	}
	if payout2.TransferID != payout.TransferID || tr2.State != mojaloop.TxnStateApproved {
		t.Fatalf("replay = %+v payout=%+v", tr2, payout2)
	}
	if got := refs(l, "mojaloop:out:"); len(got) != 2 {
		t.Fatalf("out refs after replay = %v (double payout!)", got)
	}
}

// TestTxnRequestDeclineTerminalWORM: decline is terminal (WORM) — a
// declined request can never be approved or re-opened; an approved
// request can never be declined.
func TestTxnRequestDeclineTerminalWORM(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()
	mk := func(id string) {
		t.Helper()
		if _, _, err := eng.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
			TxnRequestID: id, PayerRSA: "PEN123",
			PayeeMSISDN: "2348011111111", Amount: money.NGN(10), Currency: "NGN",
		}); err != nil {
			t.Fatal(err)
		}
	}
	mk("txn-dec")
	tr, res, err := eng.DeclineTxnRequest(ctx, "t1", "txn-dec")
	if err != nil || res != mojaloop.ResultApplied || tr.State != mojaloop.TxnStateDeclined {
		t.Fatalf("decline res=%s state=%s err=%v", res, tr.State, err)
	}
	// Decline replay: duplicate, no error.
	if _, res, err := eng.DeclineTxnRequest(ctx, "t1", "txn-dec"); err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("decline replay res=%s err=%v", res, err)
	}
	// WORM: approving a DECLINED request fails closed — no payout.
	if _, _, _, err := eng.ApproveTxnRequest(ctx, "t1", "txn-dec"); !errors.Is(err, mojaloop.ErrIllegalTransition) {
		t.Fatalf("approve-after-decline err = %v, want ErrIllegalTransition", err)
	}
	if got := refs(l, "mojaloop:out:"); len(got) != 0 {
		t.Fatalf("refs = %v (payout posted for a declined request!)", got)
	}
	// WORM: declining an APPROVED request fails closed.
	mk("txn-app")
	if _, _, _, err := eng.ApproveTxnRequest(ctx, "t1", "txn-app"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.DeclineTxnRequest(ctx, "t1", "txn-app"); !errors.Is(err, mojaloop.ErrIllegalTransition) {
		t.Fatalf("decline-after-approve err = %v, want ErrIllegalTransition", err)
	}
}

// TestTxnRequestValidation: unknown RSA / inactive RSA fail closed;
// currency and amount validated; unknown request ids 404-class.
func TestTxnRequestValidation(t *testing.T) {
	eng, _ := newEngine(t)
	ctx := context.Background()
	base := mojaloop.TxnRequestInput{
		TxnRequestID: "txn-v", PayerRSA: "PEN123",
		PayeeMSISDN: "2348011111111", Amount: money.NGN(10), Currency: "NGN",
	}
	bad := base
	bad.PayerRSA = "PEN_UNKNOWN"
	if _, _, err := eng.TransactionRequest(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("unknown RSA err = %v, want ErrPartyNotFound", err)
	}
	bad = base
	bad.PayerRSA = "PEN999" // inactive
	if _, _, err := eng.TransactionRequest(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("inactive RSA err = %v, want ErrPartyNotFound", err)
	}
	bad = base
	bad.Currency = "USD"
	if _, _, err := eng.TransactionRequest(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrUnsupportedCurrency) {
		t.Fatalf("USD err = %v, want ErrUnsupportedCurrency", err)
	}
	bad = base
	bad.Amount = 0
	if _, _, err := eng.TransactionRequest(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrInvalidAmount) {
		t.Fatalf("zero amount err = %v, want ErrInvalidAmount", err)
	}
	if _, _, _, err := eng.ApproveTxnRequest(ctx, "t1", "no-such"); !errors.Is(err, mojaloop.ErrTxnRequestNotFound) {
		t.Fatalf("approve unknown err = %v, want ErrTxnRequestNotFound", err)
	}
	if _, _, err := eng.DeclineTxnRequest(ctx, "t1", "no-such"); !errors.Is(err, mojaloop.ErrTxnRequestNotFound) {
		t.Fatalf("decline unknown err = %v, want ErrTxnRequestNotFound", err)
	}
}

// TestTxnRequestApproveHubUnreachableStaysPending: fail-closed — when
// the hub is unreachable the reserve is reversed and the request STAYS
// PENDING so the member can retry.
func TestTxnRequestApproveHubUnreachableStaysPending(t *testing.T) {
	hub := &recordHubClient{err: errors.New("connection refused")}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()
	if _, _, err := eng.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
		TxnRequestID: "txn-hub", PayerRSA: "PEN123",
		PayeeMSISDN: "2348011111111", Amount: money.NGN(75), Currency: "NGN",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := eng.ApproveTxnRequest(ctx, "t1", "txn-hub"); err == nil {
		t.Fatal("expected hub failure")
	}
	tr, ok, _ := eng.GetTxnRequest(ctx, "t1", "txn-hub")
	if !ok || tr.State != mojaloop.TxnStatePending || tr.TransferID != "" {
		t.Fatalf("request after hub failure = %+v", tr)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != 0 {
		t.Fatalf("member balance = %v (reserve stranded!)", got)
	}
}

// TestTxnRequestListFilterAndRestore: member-scoped listing filters by
// RSA PIN, and the requests rehydrate on Restore (DB-wins).
func TestTxnRequestListFilterAndRestore(t *testing.T) {
	repo := newMemRepo()
	ctx := context.Background()
	eng1, _ := newEngine(t)
	eng1.AttachRepo(repo)
	for _, id := range []string{"txn-l1", "txn-l2"} {
		if _, _, err := eng1.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
			TxnRequestID: id, PayerRSA: "PEN123",
			PayeeMSISDN: "2348011111111", Amount: money.NGN(10), Currency: "NGN",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := eng1.ListTxnRequests(ctx, "t1", ""); len(got) != 2 {
		t.Fatalf("staff list = %d, want 2", len(got))
	}
	if got := eng1.ListTxnRequests(ctx, "t1", "PEN123"); len(got) != 2 {
		t.Fatalf("member list = %d, want 2", len(got))
	}
	if got := eng1.ListTxnRequests(ctx, "t1", "PEN_NOPE"); len(got) != 0 {
		t.Fatalf("other-member list = %d, want 0", len(got))
	}
	// Restore: a PENDING request survives for the member decision.
	eng2, _ := newEngine(t)
	eng2.AttachRepo(repo)
	if err := eng2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	tr, res, err := eng2.DeclineTxnRequest(ctx, "t1", "txn-l1")
	if err != nil || res != mojaloop.ResultApplied || tr.State != mojaloop.TxnStateDeclined {
		t.Fatalf("restored decline res=%s state=%s err=%v", res, tr.State, err)
	}
	// Identical replay after restore is still a duplicate.
	if _, res, err := eng2.TransactionRequest(ctx, "t1", mojaloop.TxnRequestInput{
		TxnRequestID: "txn-l2", PayerRSA: "PEN123",
		PayeeMSISDN: "2348011111111", Amount: money.NGN(10), Currency: "NGN",
	}); err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("restored replay res=%s err=%v", res, err)
	}
}

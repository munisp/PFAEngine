package store

// Wave 18 Mojaloop transfer persistence: nil-safety of the repo
// contract (live-DB round-trip coverage is gated on TEST_DATABASE_URL
// like the other repos; the lead runs the live suite). The legal-
// transition + terminal-guard semantics are asserted engine-side in
// internal/mojaloop/mojaloop_test.go (memRepo fake mirrors the SQL
// guards).

import (
	"context"
	"testing"

	"github.com/munisp/pfaengine/internal/mojaloop"
	"github.com/munisp/pfaengine/internal/money"
)

func TestMojaloopRepoNilSafe(t *testing.T) {
	var repo *MojaloopRepo // nil receiver
	ctx := context.Background()
	tr := mojaloop.Transfer{
		TenantID: "t-nil", TransferID: "tx-nil", Direction: mojaloop.DirectionIn,
		State: mojaloop.StateCommitted, RSAPIN: "PEN1", Amount: money.NGN(1), Currency: "NGN",
	}
	if err := repo.Upsert(ctx, tr); err != nil {
		t.Fatalf("nil Upsert: %v", err)
	}
	if _, found, err := repo.Get(ctx, "t-nil", "tx-nil"); err != nil || found {
		t.Fatalf("nil Get: found=%v err=%v", found, err)
	}
	if rows, err := repo.ListByTenant(ctx, "t-nil"); err != nil || rows != nil {
		t.Fatalf("nil ListByTenant: rows=%v err=%v", rows, err)
	}
	applied, err := repo.MarkState(ctx, "t-nil", "tx-nil",
		[]mojaloop.State{mojaloop.StateReceived}, mojaloop.StateCommitted)
	if err != nil || !applied {
		t.Fatalf("nil MarkState: applied=%v err=%v", applied, err)
	}
	// Wave 20: bulk + txn-request methods are equally nil-safe.
	b := mojaloop.BulkRecord{TenantID: "t-nil", BulkTransferID: "b-nil",
		Direction: mojaloop.DirectionIn, State: mojaloop.BulkStateCommitted, ItemCount: 2}
	if err := repo.BulkUpsert(ctx, b); err != nil {
		t.Fatalf("nil BulkUpsert: %v", err)
	}
	if _, found, err := repo.BulkGet(ctx, "t-nil", "b-nil"); err != nil || found {
		t.Fatalf("nil BulkGet: found=%v err=%v", found, err)
	}
	if rows, err := repo.BulkListByTenant(ctx, "t-nil"); err != nil || rows != nil {
		t.Fatalf("nil BulkListByTenant: rows=%v err=%v", rows, err)
	}
	if applied, err := repo.BulkMarkState(ctx, "t-nil", "b-nil",
		mojaloop.BulkStateReceived, mojaloop.BulkStateCommitted); err != nil || !applied {
		t.Fatalf("nil BulkMarkState: applied=%v err=%v", applied, err)
	}
	tr2 := mojaloop.TxnRequest{TenantID: "t-nil", TxnRequestID: "txn-nil",
		State: mojaloop.TxnStatePending, RSAPIN: "PEN1", Amount: money.NGN(1), Currency: "NGN"}
	if err := repo.TxnUpsert(ctx, tr2); err != nil {
		t.Fatalf("nil TxnUpsert: %v", err)
	}
	if _, found, err := repo.TxnGet(ctx, "t-nil", "txn-nil"); err != nil || found {
		t.Fatalf("nil TxnGet: found=%v err=%v", found, err)
	}
	if rows, err := repo.TxnListByTenant(ctx, "t-nil"); err != nil || rows != nil {
		t.Fatalf("nil TxnListByTenant: rows=%v err=%v", rows, err)
	}
	if applied, err := repo.TxnMarkState(ctx, "t-nil", "txn-nil",
		mojaloop.TxnStatePending, mojaloop.TxnStateDeclined); err != nil || !applied {
		t.Fatalf("nil TxnMarkState: applied=%v err=%v", applied, err)
	}
}

func TestMojaloopRepoSatisfiesContract(t *testing.T) {
	// Compile-time contract is asserted in mojaloop_repo.go; this pins
	// the interface use through the engine type.
	var _ mojaloop.Repo = NewMojaloopRepo(nil)
}

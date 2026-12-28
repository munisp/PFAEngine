package store

// Wave 33 live-DB coverage for the proof receipt chain (migration 0046):
// idempotent insert by entry_id, tamper/collision signalling, ordered
// chain reads, tenant isolation, and the WORM trigger (UPDATE and DELETE
// must both be rejected — the hash chain is the money-truth trail).
// Gated on TEST_DATABASE_URL; every run uses a unique tenant prefix.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/proof"
)

func openProofRepo(t *testing.T) (*ProofRepo, *DB, context.Context, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tenant := "proof-" + time.Now().Format("20060102150405.000000000")
	return NewProofRepo(db), db, context.Background(), tenant
}

func proofReceipt(tenant, entryID, ref string, amount int64, prev string, at time.Time) proof.Receipt {
	return proof.Receipt{
		TenantID: tenant, EntryID: entryID, Reference: ref,
		AmountKobo:  money.Kobo(amount),
		Currency:    "NGN",
		PostedAt:    at.UTC(),
		ReceiptHash: proof.ComputeReceiptHash(tenant, entryID, ref, money.Kobo(amount), at, prev),
		PrevHash:    prev,
	}
}

func TestProofRepoSaveLoadChain(t *testing.T) {
	repo, _, ctx, tenant := openProofRepo(t)
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	r1 := proofReceipt(tenant, "le-"+tenant+"-1", "contrib:x", 770000, proof.GenesisHash, at)
	r2 := proofReceipt(tenant, "le-"+tenant+"-2", "contrib:y", 5000, r1.ReceiptHash, at.Add(time.Second))
	for _, r := range []proof.Receipt{r1, r2} {
		if err := repo.SaveReceipt(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	chain, err := repo.LoadChain(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 2 {
		t.Fatalf("chain length = %d", len(chain))
	}
	if chain[0].ID == 0 || chain[1].ID <= chain[0].ID {
		t.Fatalf("identity ids must mint and increase: %d -> %d", chain[0].ID, chain[1].ID)
	}
	if chain[0].EntryID != r1.EntryID || chain[1].PrevHash != r1.ReceiptHash ||
		chain[1].ReceiptHash != r2.ReceiptHash || chain[0].AmountKobo != 770000 {
		t.Fatalf("chain content: %+v", chain)
	}
	if chain[0].CreatedAt.IsZero() {
		t.Fatal("created_at must default to now()")
	}
	// The loaded chain re-verifies end to end through the engine.
	eng := proof.New()
	eng.AttachRepo(repo)
	if err := eng.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if rep := eng.VerifyChain(tenant); !rep.Valid || rep.Length != 2 {
		t.Fatalf("restored chain must verify: %+v", rep)
	}
	// Tenant isolation: another tenant sees nothing.
	other, err := repo.LoadChain(ctx, tenant+"-other")
	if err != nil || len(other) != 0 {
		t.Fatalf("tenant isolation: len=%d err=%v", len(other), err)
	}
}

func TestProofRepoIdempotentAndConflict(t *testing.T) {
	repo, _, ctx, tenant := openProofRepo(t)
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	r := proofReceipt(tenant, "le-"+tenant, "contrib:dup", 1000, proof.GenesisHash, at)
	if err := repo.SaveReceipt(ctx, r); err != nil {
		t.Fatal(err)
	}
	// Identical re-save (relay redelivery / backfill) is a no-op.
	if err := repo.SaveReceipt(ctx, r); err != nil {
		t.Fatalf("idempotent re-save: %v", err)
	}
	// Different content for the same entry_id is a tamper signal.
	bad := r
	bad.AmountKobo = 9999
	if err := repo.SaveReceipt(ctx, bad); !errors.Is(err, ErrReceiptConflict) {
		t.Fatalf("conflicting content must return ErrReceiptConflict, got %v", err)
	}
	chain, _ := repo.LoadChain(ctx, tenant)
	if len(chain) != 1 || chain[0].AmountKobo != 1000 {
		t.Fatalf("the original receipt must be untouched: %+v", chain)
	}
}

func TestProofRepoWORMTrigger(t *testing.T) {
	repo, db, ctx, tenant := openProofRepo(t)
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	r := proofReceipt(tenant, "le-"+tenant, "contrib:worm", 1000, proof.GenesisHash, at)
	if err := repo.SaveReceipt(ctx, r); err != nil {
		t.Fatal(err)
	}
	// Each mutation in its own transaction: a fired trigger aborts the tx,
	// so the two checks cannot share one.
	err := db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, uerr := tx.ExecContext(ctx,
			`UPDATE proof_receipt SET receipt_hash = 'tampered' WHERE entry_id = $1`, r.EntryID)
		if uerr == nil {
			return errors.New("UPDATE must be rejected by the WORM trigger")
		}
		if !strings.Contains(uerr.Error(), "append-only") {
			return uerr
		}
		return errors.New("rollback-only") // force rollback; expected path
	})
	if err == nil || !strings.Contains(err.Error(), "rollback-only") {
		t.Fatalf("UPDATE check: %v", err)
	}
	err = db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, derr := tx.ExecContext(ctx,
			`DELETE FROM proof_receipt WHERE entry_id = $1`, r.EntryID)
		if derr == nil {
			return errors.New("DELETE must be rejected by the WORM trigger")
		}
		if !strings.Contains(derr.Error(), "append-only") {
			return derr
		}
		return errors.New("rollback-only")
	})
	if err == nil || !strings.Contains(err.Error(), "rollback-only") {
		t.Fatalf("DELETE check: %v", err)
	}
	chain, _ := repo.LoadChain(ctx, tenant)
	if len(chain) != 1 || chain[0].ReceiptHash != r.ReceiptHash {
		t.Fatalf("WORM violation changed the chain: %+v", chain)
	}
}

func TestProofRepoNilSafe(t *testing.T) {
	var repo *ProofRepo
	if err := repo.SaveReceipt(context.Background(), proof.Receipt{EntryID: "x"}); err != nil {
		t.Fatal(err)
	}
	chain, err := repo.LoadChain(context.Background(), "t")
	if err != nil || chain != nil {
		t.Fatalf("nil repo reads: %v %v", chain, err)
	}
	if err := NewProofRepo(nil).SaveReceipt(context.Background(), proof.Receipt{EntryID: "x"}); err != nil {
		t.Fatal(err)
	}
}

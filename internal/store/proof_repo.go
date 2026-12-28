package store

// Wave 33 (PROOF OF PENSION): ProofRepo makes Postgres the durable home
// of the member-verifiable receipt chain (internal/proof,
// db/migrations/0046_proof_receipts.sql). Receipts are WORM — the hash
// chain is the money-truth trail, so the table's trigger rejects UPDATE
// and DELETE; this repo therefore only ever INSERTs (idempotently) and
// SELECTs.
//
// Table (0046):
//   proof_receipt (id IDENTITY PK, tenant_id, entry_id UNIQUE, reference,
//                  amount_kobo, currency, posted_at, receipt_hash,
//                  prev_hash, created_at)
//
// Idempotency: entry_id is the end-to-end key — live issuance (the
// ledger.entry.posted consumer), the at-least-once outbox relay
// redelivery and the staff backfill all converge on
// ON CONFLICT (entry_id) DO NOTHING. A CONFLICT with DIFFERENT content is
// a tamper/collision signal and is returned as an error, never silently
// overwritten (mirrors LedgerRepo.SaveEntry's ErrIDCollision contract).

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/proof"
)

// ProofRepo persists proof receipts, tenant-scoped via WithTenant. It
// implements proof.Repo. Every method is safe on a nil receiver or nil
// *DB (mirroring ledger_repo.go): writes are no-ops returning nil, reads
// return empty results.
type ProofRepo struct{ db *DB }

// NewProofRepo returns the Postgres-backed proof receipt repository.
func NewProofRepo(db *DB) *ProofRepo { return &ProofRepo{db: db} }

// ErrReceiptConflict is returned when a receipt already exists for the
// entry with DIFFERENT content — either an idempotency bug upstream or a
// tamper signal; it is never overwritten (WORM).
var ErrReceiptConflict = fmt.Errorf("proof_receipt: entry already stored with different content (WORM)")

// SaveReceipt inserts one receipt, idempotent by entry_id: re-saving
// identical content is a no-op; different content returns an error
// wrapping ErrReceiptConflict. Nil-safe.
func (r *ProofRepo) SaveReceipt(ctx context.Context, rc proof.Receipt) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, rc.TenantID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO proof_receipt
			 (tenant_id, entry_id, reference, amount_kobo, currency, posted_at, receipt_hash, prev_hash)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			 ON CONFLICT (entry_id) DO NOTHING`,
			rc.TenantID, rc.EntryID, rc.Reference, int64(rc.AmountKobo), rc.Currency,
			rc.PostedAt, rc.ReceiptHash, rc.PrevHash)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		// Already persisted: identical content means an idempotent retry
		// (relay redelivery / backfill); different content is a tamper or
		// collision signal — surface it, never overwrite the WORM chain.
		var gotTenant, gotRef, gotHash, gotPrev string
		var gotAmount int64
		err = tx.QueryRowContext(ctx,
			`SELECT tenant_id, reference, amount_kobo, receipt_hash, prev_hash
			 FROM proof_receipt WHERE entry_id = $1`, rc.EntryID).
			Scan(&gotTenant, &gotRef, &gotAmount, &gotHash, &gotPrev)
		if err != nil {
			return err
		}
		if gotTenant != rc.TenantID || gotRef != rc.Reference ||
			gotAmount != int64(rc.AmountKobo) || gotHash != rc.ReceiptHash || gotPrev != rc.PrevHash {
			return fmt.Errorf("%w: entry_id=%s", ErrReceiptConflict, rc.EntryID)
		}
		return nil
	})
}

// LoadChain returns the tenant's receipts in chain order (the identity
// id is the mint order — the chain walk is an ordered scan, cf. the
// (tenant_id, id) index). Nil-safe: empty chain, nil error.
func (r *ProofRepo) LoadChain(ctx context.Context, tenantID string) ([]proof.Receipt, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	out := []proof.Receipt{}
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, tenant_id, entry_id, reference, amount_kobo, currency,
			        posted_at, receipt_hash, prev_hash, created_at
			 FROM proof_receipt WHERE tenant_id = $1 ORDER BY id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rc proof.Receipt
			var amount int64
			if err := rows.Scan(&rc.ID, &rc.TenantID, &rc.EntryID, &rc.Reference,
				&amount, &rc.Currency, &rc.PostedAt, &rc.ReceiptHash,
				&rc.PrevHash, &rc.CreatedAt); err != nil {
				return err
			}
			rc.AmountKobo = money.Kobo(amount)
			out = append(out, rc)
		}
		return rows.Err()
	})
	return out, err
}

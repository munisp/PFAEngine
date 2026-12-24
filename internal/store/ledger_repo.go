package store

// Wave 2 (money integrity): LedgerRepo makes Postgres the single ledger
// authority for the double-entry engine (internal/ledger). Previously
// cmd/ledger, cmd/contribution and cmd/member-svc each kept a private
// in-memory ledger, so money state evaporated on restart and no
// system-wide trial balance was possible. The engine now write-throughs
// every posted entry here and rehydrates via LoadAll on boot / refresh.
//
// Tables (0001_init.sql + 0017_ledger_hardening.sql):
//   ledger_entry   (id PK, tenant_id, memo, reference, reversal_of,
//                   posted_at, seq BIGINT UNIQUE DEFAULT nextval)
//   ledger_posting (entry_id REFERENCES ledger_entry(id), account_id,
//                   debit_kobo, credit_kobo)
//   ledger_account (tenant_id, account_id, type, opened_at, metadata jsonb)
//                 — served by LedgerAccountRepo (ledger_account_repo.go).
//
// Wave 5 (0017): ledger_entry gained a monotonic seq; the durable replay
// order is now (tenant_id, seq) — strictly monotonic, replacing the old
// (posted_at, id) order that tie-broke same-microsecond entries lexically.
// Existing rows were backfilled in the old order, so replaying a pre-0017
// journal yields the identical entry sequence.
//
// Remaining known schema gap: ledger_posting has no tenant_id; tenant
// scoping joins through ledger_entry (enforced in every query below).
// Restore only replays the journal (balances of unopened accounts stay 0
// per engine semantics); account registry reads go through
// LedgerAccountRepo.

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// LedgerRepo persists ledger entries + postings, tenant-scoped via
// WithTenant. It implements ledger.Repo. Every method is safe on a nil
// receiver or nil *DB (mirroring snapshot_repo.go): writes are no-ops
// returning nil, reads return empty results.
type LedgerRepo struct{ db *DB }

// NewLedgerRepo returns the Postgres-backed ledger repository.
func NewLedgerRepo(db *DB) *LedgerRepo { return &LedgerRepo{db: db} }

// SaveEntry persists an entry and its postings atomically, idempotent by
// (tenant_id, id): re-saving identical content is a no-op. If the ID is
// already persisted with different content (cross-engine seq collision)
// it returns an error wrapping ledger.ErrIDCollision so the caller can
// retry with a fresh ID — money must never be silently dropped.
// Nil-safe: a nil receiver (DATABASE_URL unset) is a no-op returning nil.
func (r *LedgerRepo) SaveEntry(ctx context.Context, tenantID string, e ledger.Entry) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rev := any(nil)
		if e.ReversalOf != "" {
			rev = e.ReversalOf
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_entry (id, tenant_id, memo, reference, reversal_of, posted_at)
			 VALUES ($1,$2,$3,$4,$5,$6)
			 ON CONFLICT (id) DO NOTHING`,
			e.ID, tenantID, e.Memo, e.Reference, rev, e.PostedAt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// Already persisted: identical content means an idempotent
			// retry; different content means two engines minted the same
			// seq ID — surface it, never overwrite the append-only journal.
			var gotTenant, gotMemo, gotRef string
			var gotRev sql.NullString
			err := tx.QueryRowContext(ctx,
				`SELECT tenant_id, memo, reference, reversal_of FROM ledger_entry WHERE id = $1`, e.ID).
				Scan(&gotTenant, &gotMemo, &gotRef, &gotRev)
			if err != nil {
				return err
			}
			if gotTenant != tenantID || gotMemo != e.Memo || gotRef != e.Reference || gotRev.String != e.ReversalOf {
				return fmt.Errorf("%w: id=%s", ledger.ErrIDCollision, e.ID)
			}
			return nil
		}
		for _, p := range e.Postings {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO ledger_posting (entry_id, account_id, debit_kobo, credit_kobo)
				 VALUES ($1,$2,$3,$4)
				 ON CONFLICT (entry_id, account_id) DO NOTHING`,
				e.ID, p.AccountID, int64(p.Debit), int64(p.Credit)); err != nil {
				return err
			}
		}
		return nil
	})
}

// SavePosting persists a single posting idempotently by (entry_id,
// account_id). The parent entry must already exist for the tenant (the
// ledger is append-only; postings are never written without their entry).
// Nil-safe no-op when the repo has no database.
func (r *LedgerRepo) SavePosting(ctx context.Context, tenantID, entryID string, p ledger.Posting) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_posting (entry_id, account_id, debit_kobo, credit_kobo)
			 SELECT $1, $2, $3, $4
			 WHERE EXISTS (SELECT 1 FROM ledger_entry WHERE id = $1 AND tenant_id = $5)
			 ON CONFLICT (entry_id, account_id) DO NOTHING`,
			entryID, p.AccountID, int64(p.Debit), int64(p.Credit), tenantID)
		return err
	})
}

// LoadPostings returns every posting for one account, tenant-scoped via
// the parent entry, ordered by entry.seq — the durable replay order
// (0017). Nil-safe: returns nil, nil without a database.
func (r *LedgerRepo) LoadPostings(ctx context.Context, tenantID, accountID string) ([]ledger.Posting, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []ledger.Posting
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT p.account_id, p.debit_kobo, p.credit_kobo
			 FROM ledger_posting p
			 JOIN ledger_entry e ON e.id = p.entry_id
			 WHERE e.tenant_id = $1 AND p.account_id = $2
			 ORDER BY e.seq`, tenantID, accountID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p ledger.Posting
			var deb, cred int64
			if err := rows.Scan(&p.AccountID, &deb, &cred); err != nil {
				return err
			}
			p.Debit, p.Credit = money.Kobo(deb), money.Kobo(cred)
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// ComputeBalance returns debits minus credits (integer kobo) for one
// account, tenant-scoped via the parent entry. This is the raw
// debit-normal projection; callers apply the account-type sign
// convention (credit-normal accounts negate it), exactly as
// ledger.Ledger.Balance does. Nil-safe: returns 0, nil without a database.
func (r *LedgerRepo) ComputeBalance(ctx context.Context, tenantID, accountID string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, nil
	}
	var bal int64
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(p.debit_kobo),0) - COALESCE(SUM(p.credit_kobo),0)
			 FROM ledger_posting p
			 JOIN ledger_entry e ON e.id = p.entry_id
			 WHERE e.tenant_id = $1 AND p.account_id = $2`, tenantID, accountID).Scan(&bal)
	})
	return bal, err
}

// LoadAll returns the full tenant journal — entries in durable replay
// order (tenant_id, seq; 0017) with their postings — used for boot
// rehydrate and cross-engine refresh (ledger.Ledger.Restore). Nil-safe:
// returns nil, nil without a database.
func (r *LedgerRepo) LoadAll(ctx context.Context, tenantID string) ([]ledger.Entry, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []ledger.Entry
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, tenant_id, memo, reference, reversal_of, posted_at
			 FROM ledger_entry WHERE tenant_id = $1
			 ORDER BY seq`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		idx := map[string]int{}
		for rows.Next() {
			var e ledger.Entry
			var rev sql.NullString
			if err := rows.Scan(&e.ID, &e.TenantID, &e.Memo, &e.Reference, &rev, &e.PostedAt); err != nil {
				return err
			}
			e.ReversalOf = rev.String
			idx[e.ID] = len(out)
			out = append(out, e)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) == 0 {
			return nil
		}
		prows, err := tx.QueryContext(ctx,
			`SELECT p.entry_id, p.account_id, p.debit_kobo, p.credit_kobo
			 FROM ledger_posting p
			 JOIN ledger_entry e ON e.id = p.entry_id
			 WHERE e.tenant_id = $1
			 ORDER BY e.seq, p.account_id`, tenantID)
		if err != nil {
			return err
		}
		defer prows.Close()
		for prows.Next() {
			var entryID string
			var p ledger.Posting
			var deb, cred int64
			if err := prows.Scan(&entryID, &p.AccountID, &deb, &cred); err != nil {
				return err
			}
			p.Debit, p.Credit = money.Kobo(deb), money.Kobo(cred)
			i := idx[entryID]
			out[i].Postings = append(out[i].Postings, p)
		}
		return prows.Err()
	})
	return out, err
}

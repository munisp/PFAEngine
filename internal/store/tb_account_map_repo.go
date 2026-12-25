package store

// Wave 16 Track A (0036_tb_account_map.sql): TBAccountMapRepo persists
// the tenant account <-> TigerBeetle identity map that internal/tbledger
// derives deterministically. The derivation is pure (sha256), so this
// table is the REVERSE lookup (tb_id -> account_id, used by the AC-05
// parity job and ops tooling) plus the collision registry — a sha256-128
// collision would surface as a unique-key violation here instead of
// silently merging two accounts' money. Write-through is best-effort:
// tbledger.Engine reports failures via OnError and never fails a post.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/tbledger"
)

// TBAccountMapRepo persists tb_account_map rows, tenant-scoped via
// WithTenant. It implements tbledger.MappingStore. Every method is safe
// on a nil receiver or nil *DB (mirroring LedgerAccountRepo): writes are
// no-ops returning nil, reads return empty results.
type TBAccountMapRepo struct{ db *DB }

// NewTBAccountMapRepo returns the Postgres-backed mapping registry.
func NewTBAccountMapRepo(db *DB) *TBAccountMapRepo { return &TBAccountMapRepo{db: db} }

// UpsertMapping records a mapping, idempotent by (tenant_id, account_id):
// re-upserting refreshes the derived identifiers; created_at is never
// clobbered (first sighting wins). A (tenant_id, tb_id) conflict from a
// DIFFERENT account_id is the collision alarm and surfaces as an error.
// Nil-safe: a nil receiver is a no-op returning nil.
func (r *TBAccountMapRepo) UpsertMapping(ctx context.Context, tenantID string, m tbledger.Mapping) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tb_account_map (tenant_id, account_id, tb_id, tb_ledger, currency)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (tenant_id, account_id) DO UPDATE
			 SET tb_id = EXCLUDED.tb_id,
			     tb_ledger = EXCLUDED.tb_ledger,
			     currency = EXCLUDED.currency`,
			tenantID, m.AccountID, m.TBID, m.TBLedger, m.Currency)
		return err
	})
}

// MappingByTBID is the reverse lookup: tb_id hex -> full mapping.
// Nil-safe: returns ErrNotFound on a nil repo (registry disabled).
func (r *TBAccountMapRepo) MappingByTBID(ctx context.Context, tenantID, tbID string) (tbledger.Mapping, error) {
	if r == nil || r.db == nil {
		return tbledger.Mapping{}, ErrNotFound
	}
	var m tbledger.Mapping
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT account_id, tb_id, tb_ledger, currency
			 FROM tb_account_map WHERE tenant_id = $1 AND tb_id = $2`,
			tenantID, tbID).
			Scan(&m.AccountID, &m.TBID, &m.TBLedger, &m.Currency)
	})
	if err == sql.ErrNoRows {
		return tbledger.Mapping{}, ErrNotFound
	}
	if err != nil {
		return tbledger.Mapping{}, err
	}
	m.TenantID = tenantID
	return m, nil
}

// Mappings returns the tenant's full registry ordered by account_id.
// Nil-safe: returns nil, nil without a database.
func (r *TBAccountMapRepo) Mappings(ctx context.Context, tenantID string) ([]tbledger.Mapping, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []tbledger.Mapping
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT account_id, tb_id, tb_ledger, currency
			 FROM tb_account_map WHERE tenant_id = $1
			 ORDER BY account_id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m tbledger.Mapping
			if err := rows.Scan(&m.AccountID, &m.TBID, &m.TBLedger, &m.Currency); err != nil {
				return err
			}
			m.TenantID = tenantID
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

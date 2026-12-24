package store

// Wave 5 (0017_ledger_hardening.sql): LedgerAccountRepo persists the
// chart of accounts (ledger_account) that Wave 2 left in-memory only.
// The journal (ledger_entry/ledger_posting) stays WORM; ledger_account
// is deliberately NOT under the 0013 WORM triggers because account
// metadata is legitimately mutable (type correction from the backfill's
// 'UNKNOWN', display metadata, future account closing) — see the
// migration header for the full rationale.
//
// ledger.Account fields map to columns as: ID -> account_id,
// TenantID -> tenant_id, Type -> type; Name and Currency live inside
// metadata (jsonb) so the registry stays extensible without DDL.

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/munisp/pfaengine/internal/ledger"
)

// accountMetadata is the jsonb payload: everything about an account that
// is not a first-class column.
type accountMetadata struct {
	Name     string `json:"name,omitempty"`
	Currency string `json:"currency,omitempty"`
}

// LedgerAccountRepo persists account registry rows, tenant-scoped via
// WithTenant. It implements ledger.AccountRecorder. Every method is safe
// on a nil receiver or nil *DB (mirroring LedgerRepo): writes are no-ops
// returning nil, reads return empty results.
type LedgerAccountRepo struct{ db *DB }

// NewLedgerAccountRepo returns the Postgres-backed account registry.
func NewLedgerAccountRepo(db *DB) *LedgerAccountRepo { return &LedgerAccountRepo{db: db} }

// UpsertAccount records an account, idempotent by (tenant_id, account_id):
// re-upserting refreshes type and merges metadata; opened_at is never
// clobbered (first sighting wins). Nil-safe: a nil receiver is a no-op
// returning nil.
func (r *LedgerAccountRepo) UpsertAccount(ctx context.Context, tenantID string, a ledger.Account) error {
	if r == nil || r.db == nil {
		return nil
	}
	meta, err := json.Marshal(accountMetadata{Name: a.Name, Currency: a.Currency})
	if err != nil {
		return err
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_account (tenant_id, account_id, type, metadata)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (tenant_id, account_id) DO UPDATE
			 SET type = EXCLUDED.type,
			     metadata = ledger_account.metadata || EXCLUDED.metadata`,
			tenantID, a.ID, string(a.Type), meta)
		return err
	})
}

// Accounts returns the tenant's account registry ordered by account_id.
// Nil-safe: returns nil, nil without a database.
func (r *LedgerAccountRepo) Accounts(ctx context.Context, tenantID string) ([]ledger.Account, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []ledger.Account
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT account_id, type, metadata
			 FROM ledger_account WHERE tenant_id = $1
			 ORDER BY account_id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a ledger.Account
			var typ string
			var raw []byte
			if err := rows.Scan(&a.ID, &typ, &raw); err != nil {
				return err
			}
			a.TenantID = tenantID
			a.Type = ledger.AccountType(typ)
			var m accountMetadata
			if err := json.Unmarshal(raw, &m); err == nil {
				a.Name, a.Currency = m.Name, m.Currency
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

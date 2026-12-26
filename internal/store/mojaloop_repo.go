package store

// Wave 18: Postgres repository for the Mojaloop DFSP transfer ledger
// (internal/mojaloop Engine). The engine keeps its fast in-memory maps
// and writes through to this repo on every mutation; on boot it
// rehydrates via ListByTenant (Engine.Restore, DB-wins per transfer).
// See db/migrations/0037_mojaloop.sql.
//
// The row mirrors the mojaloop.Transfer domain fields one-for-one;
// money is integer kobo (DA-03). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.
//
// Durability posture: the table is terminal-state WORM (trigger
// reject_mojaloop_terminal_mutation — deletes always rejected, updates
// to SETTLED/REVERSED rows rejected). Upsert is guarded so a write-
// through can never resurrect a terminal row; MarkState only applies
// legal transitions via UPDATE ... WHERE state = <from>, so a replay
// racing a terminal write is a no-op at the DB level.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/munisp/pfaengine/internal/mojaloop"
	"github.com/munisp/pfaengine/internal/money"
)

// MojaloopRepo persists Mojaloop transfers in Postgres, tenant-scoped
// via WithTenant. It implements mojaloop.Repo.
type MojaloopRepo struct{ db *DB }

// NewMojaloopRepo returns the Postgres-backed mojaloop.Repo.
func NewMojaloopRepo(db *DB) *MojaloopRepo { return &MojaloopRepo{db: db} }

// Compile-time check: MojaloopRepo satisfies the engine contract.
var _ mojaloop.Repo = (*MojaloopRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *MojaloopRepo) nilDB() bool { return r == nil || r.db == nil }

// mojaloopCols is the canonical column list for mojaloop_transfer scans.
const mojaloopCols = `tenant_id, transfer_id, direction, state, rsa_pin,
	amount_kobo, currency, counterparty, ilp_condition, ilp_fulfil,
	bulk_transfer_id, created_at, updated_at`

// scanMojaloop scans one mojaloop_transfer row into a Transfer. The ILP
// columns are NULL-able (0038): NULL maps to "" and marks a legacy row —
// the engine's Restore then falls back to the in-memory condition.
// bulk_transfer_id is NULL-able (0039): NULL maps to "" and marks a
// single transfer / pre-0039 row.
func scanMojaloop(row interface{ Scan(...any) error }) (mojaloop.Transfer, error) {
	var t mojaloop.Transfer
	var direction, state string
	var amount int64
	var condition, fulfil, bulkID sql.NullString
	err := row.Scan(&t.TenantID, &t.TransferID, &direction, &state,
		&t.RSAPIN, &amount, &t.Currency, &t.Counterparty,
		&condition, &fulfil, &bulkID, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return mojaloop.Transfer{}, err
	}
	t.Direction = mojaloop.Direction(direction)
	t.State = mojaloop.State(state)
	t.Amount = money.Kobo(amount)
	t.Condition = condition.String
	t.Fulfil = fulfil.String
	t.BulkTransferID = bulkID.String
	return t, nil
}

// Upsert inserts or advances one transfer (mojaloop.Repo), keyed
// (tenant, transfer_id). GUARDED: the update runs only while the stored
// row is non-terminal, so a duplicate write-through — or any re-save
// racing a terminal transition — can never resurrect a SETTLED/REVERSED
// row (second line of defence under the terminal-state WORM trigger;
// first insert keeps created_at).
func (r *MojaloopRepo) Upsert(ctx context.Context, t mojaloop.Transfer) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, t.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO mojaloop_transfer
				(tenant_id, transfer_id, direction, state, rsa_pin,
				 amount_kobo, currency, counterparty, ilp_condition, ilp_fulfil,
				 bulk_transfer_id, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),NULLIF($10,''),NULLIF($11,''),$12,$13)
			ON CONFLICT (tenant_id, transfer_id) DO UPDATE SET
				state      = EXCLUDED.state,
				-- Wave 19: a re-upsert only OVERWRITES the ILP material
				-- when it carries a value, so a state-only write-through
				-- never wipes the condition/fulfil recorded earlier.
				ilp_condition = COALESCE(EXCLUDED.ilp_condition, mojaloop_transfer.ilp_condition),
				ilp_fulfil    = COALESCE(EXCLUDED.ilp_fulfil, mojaloop_transfer.ilp_fulfil),
				-- Wave 20: same preservation for the bulk anchor — batch
				-- membership is fixed at creation.
				bulk_transfer_id = COALESCE(EXCLUDED.bulk_transfer_id, mojaloop_transfer.bulk_transfer_id),
				updated_at  = now()
			WHERE mojaloop_transfer.state NOT IN ('SETTLED','REVERSED')`,
			t.TenantID, t.TransferID, string(t.Direction), string(t.State),
			t.RSAPIN, int64(t.Amount), t.Currency, t.Counterparty,
			t.Condition, t.Fulfil, t.BulkTransferID, t.CreatedAt, t.UpdatedAt)
		return err
	})
}

// Get returns the transfer under (tenant, transfer_id); found=false
// when absent.
func (r *MojaloopRepo) Get(ctx context.Context, tenantID, transferID string) (mojaloop.Transfer, bool, error) {
	if r.nilDB() {
		return mojaloop.Transfer{}, false, nil
	}
	var t mojaloop.Transfer
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		t, err = scanMojaloop(tx.QueryRowContext(ctx, `
			SELECT `+mojaloopCols+` FROM mojaloop_transfer
			WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, transferID))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return mojaloop.Transfer{}, false, nil
	}
	if err != nil {
		return mojaloop.Transfer{}, false, err
	}
	return t, true, nil
}

// ListByTenant lists a tenant's transfers for boot restore, oldest first.
func (r *MojaloopRepo) ListByTenant(ctx context.Context, tenantID string) ([]mojaloop.Transfer, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []mojaloop.Transfer
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+mojaloopCols+` FROM mojaloop_transfer
			WHERE tenant_id = $1 ORDER BY created_at, transfer_id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanMojaloop(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// MarkState applies one legal state transition at the DB level:
// UPDATE ... WHERE state = <from>. from empty means "any non-terminal
// state". applied=false when the row is absent or already past the
// guarded state (a replay racing a terminal write is a no-op, never an
// error). The terminal-state WORM trigger independently rejects
// mutation of SETTLED/REVERSED rows.
func (r *MojaloopRepo) MarkState(ctx context.Context, tenantID, transferID string, from []mojaloop.State, to mojaloop.State) (bool, error) {
	if r.nilDB() {
		return true, nil
	}
	var applied bool
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		// The from-guard is built as a literal IN list: states are
		// internal engine constants (never request input), so this is
		// injection-safe without a driver array parameter.
		guard := "AND state NOT IN ('SETTLED','REVERSED')"
		if len(from) > 0 {
			guard = "AND state IN (" + stateLiterals(from) + ")"
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE mojaloop_transfer SET state = $3, updated_at = now()
			WHERE tenant_id = $1 AND transfer_id = $2 `+guard,
			tenantID, transferID, string(to))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		applied = n > 0
		return nil
	})
	return applied, err
}

// stateLiterals renders engine states as a quoted literal list for the
// MarkState IN guard. States are internal constants only.
func stateLiterals(states []mojaloop.State) string {
	out := ""
	for i, s := range states {
		if i > 0 {
			out += ","
		}
		out += "'" + string(s) + "'"
	}
	return out
}

// ---------------------------------------------------------------------
// Wave 20: mojaloop_bulk + mojaloop_txn_request (db/migrations/0039).
// Same write-through + terminal-guard conventions as mojaloop_transfer:
// upserts never resurrect a terminal row (second line of defence under
// the WORM trigger reject_mojaloop_bulk_terminal_mutation).
// ---------------------------------------------------------------------

// bulkCols is the canonical column list for mojaloop_bulk scans.
const bulkCols = `tenant_id, bulk_transfer_id, direction, state,
	item_count, content_hash, created_at, updated_at`

func scanBulk(row interface{ Scan(...any) error }) (mojaloop.BulkRecord, error) {
	var b mojaloop.BulkRecord
	var direction, state string
	err := row.Scan(&b.TenantID, &b.BulkTransferID, &direction, &state,
		&b.ItemCount, &b.ContentHash, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return mojaloop.BulkRecord{}, err
	}
	b.Direction = mojaloop.Direction(direction)
	b.State = mojaloop.BulkState(state)
	return b, nil
}

// BulkUpsert inserts or advances one batch; GUARDED so a terminal
// (COMMITTED) row is never resurrected.
func (r *MojaloopRepo) BulkUpsert(ctx context.Context, b mojaloop.BulkRecord) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, b.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO mojaloop_bulk
				(tenant_id, bulk_transfer_id, direction, state,
				 item_count, content_hash, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, bulk_transfer_id) DO UPDATE SET
				state      = EXCLUDED.state,
				updated_at = now()
			WHERE mojaloop_bulk.state <> 'COMMITTED'`,
			b.TenantID, b.BulkTransferID, string(b.Direction), string(b.State),
			b.ItemCount, b.ContentHash, b.CreatedAt, b.UpdatedAt)
		return err
	})
}

// BulkGet returns the batch under (tenant, bulk_transfer_id);
// found=false when absent.
func (r *MojaloopRepo) BulkGet(ctx context.Context, tenantID, bulkTransferID string) (mojaloop.BulkRecord, bool, error) {
	if r.nilDB() {
		return mojaloop.BulkRecord{}, false, nil
	}
	var b mojaloop.BulkRecord
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		b, err = scanBulk(tx.QueryRowContext(ctx, `
			SELECT `+bulkCols+` FROM mojaloop_bulk
			WHERE tenant_id = $1 AND bulk_transfer_id = $2`, tenantID, bulkTransferID))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return mojaloop.BulkRecord{}, false, nil
	}
	if err != nil {
		return mojaloop.BulkRecord{}, false, err
	}
	return b, true, nil
}

// BulkListByTenant lists a tenant's batches for boot restore, oldest first.
func (r *MojaloopRepo) BulkListByTenant(ctx context.Context, tenantID string) ([]mojaloop.BulkRecord, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []mojaloop.BulkRecord
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+bulkCols+` FROM mojaloop_bulk
			WHERE tenant_id = $1 ORDER BY created_at, bulk_transfer_id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBulk(rows)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// BulkMarkState applies UPDATE ... WHERE state = <from>; applied=false
// on a replay racing a terminal write.
func (r *MojaloopRepo) BulkMarkState(ctx context.Context, tenantID, bulkTransferID string, from, to mojaloop.BulkState) (bool, error) {
	if r.nilDB() {
		return true, nil
	}
	var applied bool
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE mojaloop_bulk SET state = $3, updated_at = now()
			WHERE tenant_id = $1 AND bulk_transfer_id = $2 AND state = $4`,
			tenantID, bulkTransferID, string(to), string(from))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		applied = n > 0
		return nil
	})
	return applied, err
}

// txnCols is the canonical column list for mojaloop_txn_request scans.
const txnCols = `tenant_id, txn_request_id, state, rsa_pin, counterparty,
	amount_kobo, currency, transfer_id, content_hash, created_at, updated_at`

func scanTxn(row interface{ Scan(...any) error }) (mojaloop.TxnRequest, error) {
	var tr mojaloop.TxnRequest
	var state string
	var amount int64
	var transferID sql.NullString
	err := row.Scan(&tr.TenantID, &tr.TxnRequestID, &state, &tr.RSAPIN,
		&tr.Counterparty, &amount, &tr.Currency, &transferID,
		&tr.ContentHash, &tr.CreatedAt, &tr.UpdatedAt)
	if err != nil {
		return mojaloop.TxnRequest{}, err
	}
	tr.State = mojaloop.TxnState(state)
	tr.Amount = money.Kobo(amount)
	tr.TransferID = transferID.String
	return tr, nil
}

// TxnUpsert inserts or advances one transaction request; GUARDED so a
// terminal (APPROVED/DECLINED) row is never resurrected.
func (r *MojaloopRepo) TxnUpsert(ctx context.Context, tr mojaloop.TxnRequest) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, tr.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO mojaloop_txn_request
				(tenant_id, txn_request_id, state, rsa_pin, counterparty,
				 amount_kobo, currency, transfer_id, content_hash,
				 created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''),$9,$10,$11)
			ON CONFLICT (tenant_id, txn_request_id) DO UPDATE SET
				state        = EXCLUDED.state,
				transfer_id  = COALESCE(EXCLUDED.transfer_id, mojaloop_txn_request.transfer_id),
				updated_at   = now()
			WHERE mojaloop_txn_request.state NOT IN ('APPROVED','DECLINED')`,
			tr.TenantID, tr.TxnRequestID, string(tr.State), tr.RSAPIN,
			tr.Counterparty, int64(tr.Amount), tr.Currency, tr.TransferID,
			tr.ContentHash, tr.CreatedAt, tr.UpdatedAt)
		return err
	})
}

// TxnGet returns the request under (tenant, txn_request_id);
// found=false when absent.
func (r *MojaloopRepo) TxnGet(ctx context.Context, tenantID, txnRequestID string) (mojaloop.TxnRequest, bool, error) {
	if r.nilDB() {
		return mojaloop.TxnRequest{}, false, nil
	}
	var tr mojaloop.TxnRequest
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		tr, err = scanTxn(tx.QueryRowContext(ctx, `
			SELECT `+txnCols+` FROM mojaloop_txn_request
			WHERE tenant_id = $1 AND txn_request_id = $2`, tenantID, txnRequestID))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return mojaloop.TxnRequest{}, false, nil
	}
	if err != nil {
		return mojaloop.TxnRequest{}, false, err
	}
	return tr, true, nil
}

// TxnListByTenant lists a tenant's transaction requests (boot restore +
// member/staff listing), oldest first.
func (r *MojaloopRepo) TxnListByTenant(ctx context.Context, tenantID string) ([]mojaloop.TxnRequest, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []mojaloop.TxnRequest
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+txnCols+` FROM mojaloop_txn_request
			WHERE tenant_id = $1 ORDER BY created_at, txn_request_id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			tr, err := scanTxn(rows)
			if err != nil {
				return err
			}
			out = append(out, tr)
		}
		return rows.Err()
	})
	return out, err
}

// TxnMarkState applies UPDATE ... WHERE state = <from>; applied=false
// on a replay racing a terminal write. (The engine's txnTransition
// write-through uses TxnUpsert to persist the linked transfer_id;
// TxnMarkState remains the repo contract for state-only moves.)
func (r *MojaloopRepo) TxnMarkState(ctx context.Context, tenantID, txnRequestID string, from, to mojaloop.TxnState) (bool, error) {
	if r.nilDB() {
		return true, nil
	}
	var applied bool
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE mojaloop_txn_request SET state = $3, updated_at = now()
			WHERE tenant_id = $1 AND txn_request_id = $2 AND state = $4`,
			tenantID, txnRequestID, string(to), string(from))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		applied = n > 0
		return nil
	})
	return applied, err
}

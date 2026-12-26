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
	created_at, updated_at`

// scanMojaloop scans one mojaloop_transfer row into a Transfer. The ILP
// columns are NULL-able (0038): NULL maps to "" and marks a legacy row —
// the engine's Restore then falls back to the in-memory condition.
func scanMojaloop(row interface{ Scan(...any) error }) (mojaloop.Transfer, error) {
	var t mojaloop.Transfer
	var direction, state string
	var amount int64
	var condition, fulfil sql.NullString
	err := row.Scan(&t.TenantID, &t.TransferID, &direction, &state,
		&t.RSAPIN, &amount, &t.Currency, &t.Counterparty,
		&condition, &fulfil, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return mojaloop.Transfer{}, err
	}
	t.Direction = mojaloop.Direction(direction)
	t.State = mojaloop.State(state)
	t.Amount = money.Kobo(amount)
	t.Condition = condition.String
	t.Fulfil = fulfil.String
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
				 created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),NULLIF($10,''),$11,$12)
			ON CONFLICT (tenant_id, transfer_id) DO UPDATE SET
				state      = EXCLUDED.state,
				-- Wave 19: a re-upsert only OVERWRITES the ILP material
				-- when it carries a value, so a state-only write-through
				-- never wipes the condition/fulfil recorded earlier.
				ilp_condition = COALESCE(EXCLUDED.ilp_condition, mojaloop_transfer.ilp_condition),
				ilp_fulfil    = COALESCE(EXCLUDED.ilp_fulfil, mojaloop_transfer.ilp_fulfil),
				updated_at  = now()
			WHERE mojaloop_transfer.state NOT IN ('SETTLED','REVERSED')`,
			t.TenantID, t.TransferID, string(t.Direction), string(t.State),
			t.RSAPIN, int64(t.Amount), t.Currency, t.Counterparty,
			t.Condition, t.Fulfil, t.CreatedAt, t.UpdatedAt)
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

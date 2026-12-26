package store

// Wave 20 Track A (NFR-10): Postgres repository for the PPP account
// registry (internal/micropension). member-svc keeps its fast in-memory
// account map and writes through to this repo on every account mutation;
// on boot it rehydrates via LoadAccounts (micropension.RestoreAccounts,
// DB-wins per person). See db/migrations/0041_micropension.sql.
//
// The row mirrors the micropension.Account domain fields one-for-one
// (ledger = the contribution journal mirror as JSONB) except the
// contingent-withdrawal register, which stays authoritative in
// micropension_withdrawal (0027). Money is integer kobo (DA-03). A nil
// receiver (or nil DB) is a safe no-op, matching the platform's nil-safe
// repo convention.

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
)

// MicroRepo persists PPP accounts in Postgres, tenant-scoped via
// WithTenant. It implements micropension.MicroRepo.
type MicroRepo struct{ db *DB }

// NewMicroRepo returns the Postgres-backed micropension.MicroRepo.
func NewMicroRepo(db *DB) *MicroRepo { return &MicroRepo{db: db} }

// Compile-time check: MicroRepo satisfies the engine contract.
var _ micropension.MicroRepo = (*MicroRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *MicroRepo) nilDB() bool { return r == nil || r.db == nil }

// microAccountCols is the canonical column list for micropension_account
// scans.
const microAccountCols = `tenant_id, person_id, COALESCE(owner_id,''),
	contingent_kobo, retirement_kobo, opened_at, first_contribution_at,
	last_contingent_withdrawal_at, contingent_split_pct,
	formal_remittance_since, converted_to_cps, converted_at, ledger`

// scanMicroAccount scans one micropension_account row into an
// AccountRow.
func scanMicroAccount(row interface{ Scan(...any) error }) (micropension.AccountRow, error) {
	var out micropension.AccountRow
	var (
		contingent, retirement int64
		openedAt, firstContrib sql.NullTime
		lastWithdrawal         sql.NullTime
		splitPct               sql.NullInt64
		formalSince            sql.NullTime
		convertedAt            sql.NullTime
		ledgerJSON             []byte
	)
	err := row.Scan(&out.TenantID, &out.PersonID, &out.Account.OwnerID,
		&contingent, &retirement, &openedAt, &firstContrib,
		&lastWithdrawal, &splitPct, &formalSince,
		&out.Account.ConvertedToCPS, &convertedAt, &ledgerJSON)
	if err != nil {
		return micropension.AccountRow{}, err
	}
	out.Account.Contingent = money.Kobo(contingent)
	out.Account.Retirement = money.Kobo(retirement)
	if openedAt.Valid {
		out.Account.OpenedAt = openedAt.Time
	}
	if firstContrib.Valid {
		out.Account.FirstContribution = firstContrib.Time
	}
	if lastWithdrawal.Valid {
		out.Account.LastContingentWithdrawal = lastWithdrawal.Time
	}
	if splitPct.Valid {
		pct := int(splitPct.Int64)
		out.Account.ContingentSplitPct = &pct
	}
	if formalSince.Valid {
		out.Account.FormalRemittanceSince = formalSince.Time
	}
	if convertedAt.Valid {
		out.Account.ConvertedAt = convertedAt.Time
	}
	if len(ledgerJSON) > 0 {
		if err := json.Unmarshal(ledgerJSON, &out.Account.Ledger); err != nil {
			return micropension.AccountRow{}, err
		}
	}
	return out, nil
}

// SaveAccount upserts one PPP account keyed (tenant, person)
// (micropension.MicroRepo). The CPS conversion is terminal at the DB
// level: the update only advances a row still unconverted, so a stale
// write-through racing the conversion can never resurrect a converted
// account's balances. Monotonic fields keep their engine semantics
// against stale saves: opened_at / first_contribution_at are
// first-write-wins (COALESCE), the 7-day cadence clock never rewinds (GREATEST), the
// formal-remittance clock keeps the earliest observation (LEAST), and a
// once-set split override is never cleared by a legacy row.
func (r *MicroRepo) SaveAccount(ctx context.Context, row micropension.AccountRow) error {
	if r.nilDB() {
		return nil
	}
	a := row.Account
	ledgerJSON, err := json.Marshal(a.Ledger)
	if err != nil {
		return err
	}
	if a.Ledger == nil {
		ledgerJSON = []byte("[]")
	}
	var splitPct any
	if a.ContingentSplitPct != nil {
		splitPct = *a.ContingentSplitPct
	}
	return r.db.WithTenant(ctx, row.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO micropension_account
				(tenant_id, person_id, owner_id, contingent_kobo, retirement_kobo,
				 opened_at, first_contribution_at, last_contingent_withdrawal_at,
				 contingent_split_pct, formal_remittance_since,
				 converted_to_cps, converted_at, ledger)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (tenant_id, person_id) DO UPDATE SET
				owner_id                     = EXCLUDED.owner_id,
				contingent_kobo              = EXCLUDED.contingent_kobo,
				retirement_kobo              = EXCLUDED.retirement_kobo,
				opened_at                    = COALESCE(micropension_account.opened_at, EXCLUDED.opened_at),
				first_contribution_at        = COALESCE(micropension_account.first_contribution_at, EXCLUDED.first_contribution_at),
				last_contingent_withdrawal_at = CASE
					WHEN micropension_account.last_contingent_withdrawal_at IS NULL THEN EXCLUDED.last_contingent_withdrawal_at
					WHEN EXCLUDED.last_contingent_withdrawal_at IS NULL THEN micropension_account.last_contingent_withdrawal_at
					ELSE GREATEST(micropension_account.last_contingent_withdrawal_at, EXCLUDED.last_contingent_withdrawal_at) END,
				contingent_split_pct         = COALESCE(EXCLUDED.contingent_split_pct, micropension_account.contingent_split_pct),
				formal_remittance_since      = CASE
					WHEN micropension_account.formal_remittance_since IS NULL THEN EXCLUDED.formal_remittance_since
					WHEN EXCLUDED.formal_remittance_since IS NULL THEN micropension_account.formal_remittance_since
					ELSE LEAST(micropension_account.formal_remittance_since, EXCLUDED.formal_remittance_since) END,
				converted_to_cps             = EXCLUDED.converted_to_cps,
				converted_at                 = EXCLUDED.converted_at,
				ledger                       = EXCLUDED.ledger,
				updated_at                   = now()
			WHERE NOT micropension_account.converted_to_cps`,
			row.TenantID, row.PersonID, a.OwnerID, int64(a.Contingent), int64(a.Retirement),
			nullTime(a.OpenedAt, true), nullTime(a.FirstContribution, true),
			nullTime(a.LastContingentWithdrawal, true), splitPct,
			nullTime(a.FormalRemittanceSince, true),
			a.ConvertedToCPS, nullTime(a.ConvertedAt, a.ConvertedToCPS), ledgerJSON)
		return err
	})
}

// LoadAccounts lists a tenant's PPP account rows for boot restore,
// oldest update first (micropension.MicroRepo).
func (r *MicroRepo) LoadAccounts(ctx context.Context, tenantID string) ([]micropension.AccountRow, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []micropension.AccountRow
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+microAccountCols+` FROM micropension_account
			WHERE tenant_id = $1 ORDER BY updated_at, person_id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := scanMicroAccount(rows)
			if err != nil {
				return err
			}
			out = append(out, row)
		}
		return rows.Err()
	})
	return out, err
}

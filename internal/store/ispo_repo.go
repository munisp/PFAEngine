package store

// Wave 15 (Track C, NFR-10): Postgres repository for the ISPO
// (Irrevocable Standing Payment Order) register + monthly deduction
// schedule (internal/ispo). The engine keeps its fast in-memory maps and
// writes through to this repo on every mutation; on boot / lazy
// first-touch it rehydrates via LoadInstruments/LoadDeductions
// (ispo.Engine.Restore, DB-wins per row). See db/migrations/0035_ispo.sql.
//
// The repo also carries the PayrollSource read the SCHEDULE_LINKED
// derivation consumes: PeriodGrossKobo resolves a payroll schedule ref +
// YYYY-MM period to the schedule's gross payroll from the DURABLE payroll
// data (contribution lines, 0001) — the same cross-table read-only
// convention as GroupLifeRepo.AnnualEmolumentKobo. hasData=false when the
// schedule has no contribution rows for the period — the engine then
// fails closed with a data_gap deduction (expected_kobo=0), never a
// vacuous amount.
//
// Money is integer kobo (DA-03). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/ispo"
	"github.com/munisp/pfaengine/internal/money"
)

// ISPORepo persists ISPO instruments + deductions in Postgres,
// tenant-scoped via WithTenant. It implements ispo.Repo.
type ISPORepo struct{ db *DB }

// NewISPORepo returns the Postgres-backed ispo.Repo.
func NewISPORepo(db *DB) *ISPORepo { return &ISPORepo{db: db} }

// Compile-time checks: ISPORepo satisfies the register contract and the
// payroll seam.
var (
	_ ispo.Repo          = (*ISPORepo)(nil)
	_ ispo.PayrollSource = (*ISPORepo)(nil)
)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *ISPORepo) nilDB() bool { return r == nil || r.db == nil }

// ispoInstrumentCols is the canonical column list for ispo_instrument
// scans.
const ispoInstrumentCols = `tenant_id, id, employer_id, issuer_ref, kind,
	amount_kobo, COALESCE(payroll_schedule_ref,''), status, signed_on,
	effective_from, revoked_on, COALESCE(registered_by,''), created_at, updated_at`

// scanISPOInstrument scans one ispo_instrument row.
func scanISPOInstrument(row interface{ Scan(...any) error }) (ispo.Instrument, error) {
	var i ispo.Instrument
	var amount sql.NullInt64
	var revokedOn sql.NullTime
	err := row.Scan(&i.TenantID, &i.ID, &i.EmployerID, &i.IssuerRef, &i.Kind,
		&amount, &i.PayrollScheduleRef, &i.Status, &i.SignedOn,
		&i.EffectiveFrom, &revokedOn, &i.RegisteredBy, &i.CreatedAt, &i.UpdatedAt)
	if err != nil {
		return ispo.Instrument{}, err
	}
	if amount.Valid {
		k := money.Kobo(amount.Int64)
		i.AmountKobo = &k
	}
	if revokedOn.Valid {
		d := revokedOn.Time
		i.RevokedOn = &d
	}
	return i, nil
}

// ispoDeductionCols is the canonical column list for ispo_deduction
// scans.
const ispoDeductionCols = `tenant_id, instrument_id, period, expected_kobo,
	executed_kobo, status, executed_at, COALESCE(ledger_ref,''),
	COALESCE(shortfall_reason,''), COALESCE(waived_by,''), created_at, updated_at`

// scanISPODeduction scans one ispo_deduction row.
func scanISPODeduction(row interface{ Scan(...any) error }) (ispo.Deduction, error) {
	var d ispo.Deduction
	var expected, executed int64
	var executedAt sql.NullTime
	err := row.Scan(&d.TenantID, &d.InstrumentID, &d.Period, &expected,
		&executed, &d.Status, &executedAt, &d.LedgerRef,
		&d.ShortfallReason, &d.WaivedBy, &d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		return ispo.Deduction{}, err
	}
	d.ExpectedKobo = money.Kobo(expected)
	d.ExecutedKobo = money.Kobo(executed)
	if executedAt.Valid {
		t := executedAt.Time
		d.ExecutedAt = &t
	}
	return d, nil
}

// SaveInstrument upserts one ISPO instrument (ispo.Repo), keyed
// (tenant, id): the first insert keeps created_at; later saves
// (supersede / suspend / revoke transitions) update the mutable state.
func (r *ISPORepo) SaveInstrument(ctx context.Context, i ispo.Instrument) error {
	if r.nilDB() {
		return nil
	}
	var amount any
	if i.AmountKobo != nil {
		amount = int64(*i.AmountKobo)
	}
	var revoked any
	if i.RevokedOn != nil {
		revoked = *i.RevokedOn
	}
	return r.db.WithTenant(ctx, i.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO ispo_instrument
				(tenant_id, id, employer_id, issuer_ref, kind, amount_kobo,
				 payroll_schedule_ref, status, signed_on, effective_from,
				 revoked_on, registered_by, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				employer_id          = EXCLUDED.employer_id,
				issuer_ref           = EXCLUDED.issuer_ref,
				kind                 = EXCLUDED.kind,
				amount_kobo          = EXCLUDED.amount_kobo,
				payroll_schedule_ref = EXCLUDED.payroll_schedule_ref,
				status               = EXCLUDED.status,
				signed_on            = EXCLUDED.signed_on,
				effective_from       = EXCLUDED.effective_from,
				revoked_on           = EXCLUDED.revoked_on,
				registered_by        = EXCLUDED.registered_by,
				updated_at           = now()`,
			i.TenantID, i.ID, i.EmployerID, i.IssuerRef, string(i.Kind),
			amount, nullString(i.PayrollScheduleRef), string(i.Status),
			i.SignedOn, i.EffectiveFrom, revoked, nullString(i.RegisteredBy),
			i.CreatedAt)
		return err
	})
}

// LoadInstruments lists a tenant's instruments for boot restore, oldest
// first.
func (r *ISPORepo) LoadInstruments(ctx context.Context, tenantID string) ([]ispo.Instrument, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []ispo.Instrument
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+ispoInstrumentCols+` FROM ispo_instrument
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			i, err := scanISPOInstrument(rows)
			if err != nil {
				return err
			}
			out = append(out, i)
		}
		return rows.Err()
	})
	return out, err
}

// SaveDeduction upserts one ISPO deduction (ispo.Repo), keyed
// (tenant, instrument_id, period): the first insert keeps created_at;
// later saves (execute / waive transitions) update the mutable state.
func (r *ISPORepo) SaveDeduction(ctx context.Context, d ispo.Deduction) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, d.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO ispo_deduction
				(tenant_id, instrument_id, period, expected_kobo, executed_kobo,
				 status, executed_at, ledger_ref, shortfall_reason, waived_by,
				 created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (tenant_id, instrument_id, period) DO UPDATE SET
				expected_kobo    = EXCLUDED.expected_kobo,
				executed_kobo    = EXCLUDED.executed_kobo,
				status           = EXCLUDED.status,
				executed_at      = EXCLUDED.executed_at,
				ledger_ref       = EXCLUDED.ledger_ref,
				shortfall_reason = EXCLUDED.shortfall_reason,
				waived_by        = EXCLUDED.waived_by,
				updated_at       = now()`,
			d.TenantID, d.InstrumentID, d.Period, int64(d.ExpectedKobo),
			int64(d.ExecutedKobo), string(d.Status), nullTimePtr(d.ExecutedAt),
			nullString(d.LedgerRef), nullString(d.ShortfallReason),
			nullString(d.WaivedBy), d.CreatedAt)
		return err
	})
}

// LoadDeductions lists a tenant's deductions for boot restore, ordered
// by (instrument, period).
func (r *ISPORepo) LoadDeductions(ctx context.Context, tenantID string) ([]ispo.Deduction, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []ispo.Deduction
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+ispoDeductionCols+` FROM ispo_deduction
			WHERE tenant_id = $1 ORDER BY instrument_id, period`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanISPODeduction(rows)
			if err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// PeriodGrossKobo is the ispo.PayrollSource read for SCHEDULE_LINKED
// instruments: the gross payroll covered by payroll schedule ref
// scheduleRef for one YYYY-MM period, summed from the DURABLE
// contribution lines (contribution.gross_kobo, 0001) under the matching
// contribution_schedule. has=false when the schedule/period has no
// contribution rows — the engine then records a fail-closed data_gap
// deduction (expected_kobo=0).
func (r *ISPORepo) PeriodGrossKobo(ctx context.Context, tenant, scheduleRef, period string) (money.Kobo, bool, error) {
	if r.nilDB() {
		return 0, false, nil
	}
	var gross sql.NullInt64
	err := r.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT SUM(c.gross_kobo)
			FROM contribution c
			JOIN contribution_schedule s ON s.id = c.schedule_id AND s.tenant_id = c.tenant_id
			WHERE c.tenant_id = $1 AND s.id = $2 AND s.period = $3`,
			tenant, scheduleRef, period).Scan(&gross)
	})
	if err != nil {
		return 0, false, err
	}
	if !gross.Valid || gross.Int64 <= 0 {
		return 0, false, nil
	}
	return money.Kobo(gross.Int64), true, nil
}

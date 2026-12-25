package store

// Wave 15 (Track B, NFR-10): Postgres repository for the accrued-rights
// actuarial valuation (internal/accrued). The engine keeps its fast
// in-memory maps and writes through to this repo on every mutation; on
// boot / lazy first-touch it rehydrates via LoadAll
// (accrued.Engine.Restore, DB-wins per run/right). See
// db/migrations/0034_accrued.sql.
//
// The rows mirror the domain structs one-for-one: params and factors are
// JSONB documents (the run's actuarial assumptions / the member's
// integer per-mille factors), reviewed_by / reviewed_at / submitted_at
// are NULL-able lifecycle stamps, and notes is empty-string-backed.
// Money is integer kobo (DA-03). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/munisp/pfaengine/internal/accrued"
	"github.com/munisp/pfaengine/internal/money"
)

// AccruedRepo persists accrued-rights valuation runs in Postgres,
// tenant-scoped via WithTenant. It implements accrued.Repo.
type AccruedRepo struct{ db *DB }

// NewAccruedRepo returns the Postgres-backed accrued.Repo.
func NewAccruedRepo(db *DB) *AccruedRepo { return &AccruedRepo{db: db} }

// Compile-time check: AccruedRepo satisfies the engine contract.
var _ accrued.Repo = (*AccruedRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *AccruedRepo) nilDB() bool { return r == nil || r.db == nil }

// accruedRunCols is the canonical column list for accrued_valuation_run
// scans.
const accruedRunCols = `tenant_id, id, employer_id, params, status,
	members, total_accrued_kobo, computed_by, computed_at, reviewed_by,
	reviewed_at, submitted_at, notes, created_at`

// scanAccruedRun scans one accrued_valuation_run row into an
// accrued.Run.
func scanAccruedRun(row interface{ Scan(...any) error }) (accrued.Run, error) {
	var ru accrued.Run
	var params []byte
	var status string
	var total int64
	var reviewedBy sql.NullString
	var reviewedAt, submittedAt sql.NullTime
	var createdAt sql.NullTime
	err := row.Scan(&ru.TenantID, &ru.ID, &ru.EmployerID, &params, &status,
		&ru.Members, &total, &ru.ComputedBy, &ru.ComputedAt, &reviewedBy,
		&reviewedAt, &submittedAt, &ru.Notes, &createdAt)
	if err != nil {
		return accrued.Run{}, err
	}
	if err := json.Unmarshal(params, &ru.Params); err != nil {
		return accrued.Run{}, err
	}
	ru.Status = accrued.RunStatus(status)
	ru.TotalAccruedKobo = money.Kobo(total)
	ru.ReviewedBy = reviewedBy.String
	if reviewedAt.Valid {
		at := reviewedAt.Time
		ru.ReviewedAt = &at
	}
	if submittedAt.Valid {
		at := submittedAt.Time
		ru.SubmittedAt = &at
	}
	return ru, nil
}

// SaveRun upserts one valuation run (accrued.Repo), keyed (tenant, id):
// the first insert keeps created_at; the review/submit transitions update
// the lifecycle stamps and status. The update is guarded against moving a
// SUBMITTED (terminal) row backwards — the engine state machine at the DB
// level.
func (r *AccruedRepo) SaveRun(ctx context.Context, ru accrued.Run) error {
	if r.nilDB() {
		return nil
	}
	params, err := json.Marshal(ru.Params)
	if err != nil {
		return err
	}
	return r.db.WithTenant(ctx, ru.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO accrued_valuation_run
				(tenant_id, id, employer_id, params, status, members,
				 total_accrued_kobo, computed_by, computed_at, reviewed_by,
				 reviewed_at, submitted_at, notes)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				employer_id        = EXCLUDED.employer_id,
				params             = EXCLUDED.params,
				status             = EXCLUDED.status,
				members            = EXCLUDED.members,
				total_accrued_kobo = EXCLUDED.total_accrued_kobo,
				computed_by        = EXCLUDED.computed_by,
				computed_at        = EXCLUDED.computed_at,
				reviewed_by        = EXCLUDED.reviewed_by,
				reviewed_at        = EXCLUDED.reviewed_at,
				submitted_at       = EXCLUDED.submitted_at,
				notes              = EXCLUDED.notes,
				updated_at         = now()
			WHERE accrued_valuation_run.status <> 'SUBMITTED'`,
			ru.TenantID, ru.ID, ru.EmployerID, params, string(ru.Status),
			ru.Members, int64(ru.TotalAccruedKobo), ru.ComputedBy,
			ru.ComputedAt, nullString(ru.ReviewedBy), nullTimePtr(ru.ReviewedAt),
			nullTimePtr(ru.SubmittedAt), ru.Notes)
		return err
	})
}

// accruedRightCols is the canonical column list for accrued_right scans.
const accruedRightCols = `tenant_id, run_id, member_ref, dob, hire_date,
	transition_date, terminal_annual_salary_kobo, service_years_mille,
	annual_pension_kobo, accrued_kobo, redeemed_kobo, factors`

// scanAccruedRight scans one accrued_right row into an accrued.Right.
func scanAccruedRight(row interface{ Scan(...any) error }) (accrued.Right, error) {
	var rt accrued.Right
	var salary, pension, accruedKobo, redeemed int64
	var factors []byte
	err := row.Scan(&rt.TenantID, &rt.RunID, &rt.MemberRef, &rt.DOB,
		&rt.HireDate, &rt.TransitionDate, &salary, &rt.ServiceYearsMille,
		&pension, &accruedKobo, &redeemed, &factors)
	if err != nil {
		return accrued.Right{}, err
	}
	if err := json.Unmarshal(factors, &rt.Factors); err != nil {
		return accrued.Right{}, err
	}
	// DATE columns scan in the session zone; normalize to UTC so the
	// round-tripped struct compares equal to the engine's UTC dates.
	rt.DOB = rt.DOB.UTC()
	rt.HireDate = rt.HireDate.UTC()
	rt.TransitionDate = rt.TransitionDate.UTC()
	rt.TerminalAnnualSalaryKobo = money.Kobo(salary)
	rt.AnnualPensionKobo = money.Kobo(pension)
	rt.AccruedKobo = money.Kobo(accruedKobo)
	rt.RedeemedKobo = money.Kobo(redeemed)
	return rt, nil
}

// SaveRight upserts one member right (accrued.Repo), keyed
// (tenant, run_id, member_ref): the first insert keeps created_at; the
// redemption hook advances redeemed_kobo (the CHECK bound
// redeemed_kobo <= accrued_kobo is the last line of defence behind the
// engine's fail-closed validation).
func (r *AccruedRepo) SaveRight(ctx context.Context, rt accrued.Right) error {
	if r.nilDB() {
		return nil
	}
	factors, err := json.Marshal(rt.Factors)
	if err != nil {
		return err
	}
	return r.db.WithTenant(ctx, rt.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO accrued_right
				(tenant_id, run_id, member_ref, dob, hire_date,
				 transition_date, terminal_annual_salary_kobo,
				 service_years_mille, annual_pension_kobo, accrued_kobo,
				 redeemed_kobo, factors)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT (tenant_id, run_id, member_ref) DO UPDATE SET
				dob                         = EXCLUDED.dob,
				hire_date                   = EXCLUDED.hire_date,
				transition_date             = EXCLUDED.transition_date,
				terminal_annual_salary_kobo = EXCLUDED.terminal_annual_salary_kobo,
				service_years_mille         = EXCLUDED.service_years_mille,
				annual_pension_kobo         = EXCLUDED.annual_pension_kobo,
				accrued_kobo                = EXCLUDED.accrued_kobo,
				redeemed_kobo               = EXCLUDED.redeemed_kobo,
				factors                     = EXCLUDED.factors,
				updated_at                  = now()`,
			rt.TenantID, rt.RunID, rt.MemberRef, rt.DOB, rt.HireDate,
			rt.TransitionDate, int64(rt.TerminalAnnualSalaryKobo),
			rt.ServiceYearsMille, int64(rt.AnnualPensionKobo),
			int64(rt.AccruedKobo), int64(rt.RedeemedKobo), factors)
		return err
	})
}

// LoadAll lists a tenant's runs and rights for boot restore, oldest
// first.
func (r *AccruedRepo) LoadAll(ctx context.Context, tenantID string) ([]accrued.Run, []accrued.Right, error) {
	if r.nilDB() {
		return nil, nil, nil
	}
	var runs []accrued.Run
	var rights []accrued.Right
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rrows, err := tx.QueryContext(ctx, `
			SELECT `+accruedRunCols+` FROM accrued_valuation_run
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rrows.Close()
		for rrows.Next() {
			ru, err := scanAccruedRun(rrows)
			if err != nil {
				return err
			}
			runs = append(runs, ru)
		}
		if err := rrows.Err(); err != nil {
			return err
		}
		qrows, err := tx.QueryContext(ctx, `
			SELECT `+accruedRightCols+` FROM accrued_right
			WHERE tenant_id = $1 ORDER BY run_id, member_ref`, tenantID)
		if err != nil {
			return err
		}
		defer qrows.Close()
		for qrows.Next() {
			rt, err := scanAccruedRight(qrows)
			if err != nil {
				return err
			}
			rights = append(rights, rt)
		}
		return qrows.Err()
	})
	return runs, rights, err
}

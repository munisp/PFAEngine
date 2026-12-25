package store

// Wave 13 (Track F, NFR-10): Postgres repository for the annuity
// marketplace quote register and the programmed-withdrawal autopay
// payout schedules (internal/annuity). The engine keeps its fast
// in-memory maps and writes through to this repo on every mutation; on
// boot / lazy first-touch it rehydrates via LoadAll
// (annuity.Engine.Restore, DB-wins per quote/schedule/run). See
// db/migrations/0031_annuity.sql.
//
// The rows mirror the domain structs one-for-one: effective_to /
// amount_kobo / pct_mille / last_run_at are NULL-able, and
// failure_reason is NULL while a run is not FAILED. Money is integer
// kobo (DA-03). A nil receiver (or nil DB) is a safe no-op, matching
// the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/annuity"
	"github.com/munisp/pfaengine/internal/money"
)

// AnnuityRepo persists the annuity register in Postgres, tenant-scoped
// via WithTenant. It implements annuity.Repo.
type AnnuityRepo struct{ db *DB }

// NewAnnuityRepo returns the Postgres-backed annuity.Repo.
func NewAnnuityRepo(db *DB) *AnnuityRepo { return &AnnuityRepo{db: db} }

// Compile-time check: AnnuityRepo satisfies the engine contract.
var _ annuity.Repo = (*AnnuityRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *AnnuityRepo) nilDB() bool { return r == nil || r.db == nil }

// annuityQuoteCols is the canonical column list for annuity_quote scans.
const annuityQuoteCols = `tenant_id, id, insurer_name, insurer_licence,
	product_name, min_age, max_age, sex, guarantee_years,
	monthly_income_per_million_kobo, effective_from, effective_to, status,
	created_at, updated_at`

// scanAnnuityQuote scans one annuity_quote row into an
// annuity.AnnuityQuote.
func scanAnnuityQuote(row interface{ Scan(...any) error }) (annuity.AnnuityQuote, error) {
	var q annuity.AnnuityQuote
	var income int64
	var sex, status string
	var effectiveTo sql.NullTime
	err := row.Scan(&q.TenantID, &q.ID, &q.InsurerName, &q.InsurerLicence,
		&q.ProductName, &q.MinAge, &q.MaxAge, &sex, &q.GuaranteeYears,
		&income, &q.EffectiveFrom, &effectiveTo, &status,
		&q.CreatedAt, &q.UpdatedAt)
	if err != nil {
		return annuity.AnnuityQuote{}, err
	}
	q.MonthlyPerMillion = money.Kobo(income)
	q.Sex = annuity.QuoteSex(sex)
	q.Status = annuity.QuoteStatus(status)
	if effectiveTo.Valid {
		to := effectiveTo.Time
		q.EffectiveTo = &to
	}
	return q, nil
}

// SaveQuote upserts one annuity quote (annuity.Repo), keyed
// (tenant, id): the first insert keeps created_at; the withdrawal
// transition flips status/updated_at.
func (r *AnnuityRepo) SaveQuote(ctx context.Context, q annuity.AnnuityQuote) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, q.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO annuity_quote
				(tenant_id, id, insurer_name, insurer_licence, product_name,
				 min_age, max_age, sex, guarantee_years,
				 monthly_income_per_million_kobo, effective_from, effective_to,
				 status, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				insurer_name    = EXCLUDED.insurer_name,
				insurer_licence = EXCLUDED.insurer_licence,
				product_name    = EXCLUDED.product_name,
				min_age         = EXCLUDED.min_age,
				max_age         = EXCLUDED.max_age,
				sex             = EXCLUDED.sex,
				guarantee_years = EXCLUDED.guarantee_years,
				monthly_income_per_million_kobo = EXCLUDED.monthly_income_per_million_kobo,
				effective_from  = EXCLUDED.effective_from,
				effective_to    = EXCLUDED.effective_to,
				status          = EXCLUDED.status,
				updated_at      = now()`,
			q.TenantID, q.ID, q.InsurerName, q.InsurerLicence, q.ProductName,
			q.MinAge, q.MaxAge, string(q.Sex), q.GuaranteeYears,
			int64(q.MonthlyPerMillion), q.EffectiveFrom, nullTimePtr(q.EffectiveTo),
			string(q.Status), q.CreatedAt)
		return err
	})
}

// withdrawalScheduleCols is the canonical column list for
// withdrawal_schedule scans.
const withdrawalScheduleCols = `tenant_id, id, member_id, kind, amount_kobo,
	pct_mille, monthday, bank_ref, status, next_run_on, last_run_at,
	fail_count, created_at, updated_at`

// scanWithdrawalSchedule scans one withdrawal_schedule row into an
// annuity.Schedule.
func scanWithdrawalSchedule(row interface{ Scan(...any) error }) (annuity.Schedule, error) {
	var s annuity.Schedule
	var amount sql.NullInt64
	var pct sql.NullInt64
	var kind, status string
	var lastRunAt sql.NullTime
	err := row.Scan(&s.TenantID, &s.ID, &s.MemberID, &kind, &amount, &pct,
		&s.Monthday, &s.BankRef, &status, &s.NextRunOn, &lastRunAt,
		&s.FailCount, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return annuity.Schedule{}, err
	}
	s.Kind = annuity.ScheduleKind(kind)
	s.Status = annuity.ScheduleStatus(status)
	if amount.Valid {
		a := money.Kobo(amount.Int64)
		s.AmountKobo = &a
	}
	if pct.Valid {
		p := int(pct.Int64)
		s.PctMille = &p
	}
	if lastRunAt.Valid {
		at := lastRunAt.Time
		s.LastRunAt = &at
	}
	return s, nil
}

// SaveSchedule upserts one withdrawal schedule (annuity.Repo), keyed
// (tenant, id): the first insert keeps created_at; later saves
// (pause/resume/cancel, calendar advance, fail_count / last_run_at
// transitions) update the mutable state.
func (r *AnnuityRepo) SaveSchedule(ctx context.Context, s annuity.Schedule) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, s.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO withdrawal_schedule
				(tenant_id, id, member_id, kind, amount_kobo, pct_mille,
				 monthday, bank_ref, status, next_run_on, last_run_at,
				 fail_count, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				member_id   = EXCLUDED.member_id,
				kind        = EXCLUDED.kind,
				amount_kobo = EXCLUDED.amount_kobo,
				pct_mille   = EXCLUDED.pct_mille,
				monthday    = EXCLUDED.monthday,
				bank_ref    = EXCLUDED.bank_ref,
				status      = EXCLUDED.status,
				next_run_on = EXCLUDED.next_run_on,
				last_run_at = EXCLUDED.last_run_at,
				fail_count  = EXCLUDED.fail_count,
				updated_at  = now()`,
			s.TenantID, s.ID, s.MemberID, string(s.Kind),
			nullKobo(s.AmountKobo), nullInt(s.PctMille), s.Monthday, s.BankRef,
			string(s.Status), s.NextRunOn, nullTimePtr(s.LastRunAt),
			s.FailCount, s.CreatedAt)
		return err
	})
}

// withdrawalScheduleRunCols is the canonical column list for
// withdrawal_schedule_run scans.
const withdrawalScheduleRunCols = `tenant_id, schedule_id, run_on, period,
	status, ledger_ref, amount_kobo, COALESCE(failure_reason,''), created_at`

// scanScheduleRun scans one withdrawal_schedule_run row.
func scanScheduleRun(row interface{ Scan(...any) error }) (annuity.ScheduleRun, error) {
	var r annuity.ScheduleRun
	var amount int64
	var status string
	err := row.Scan(&r.TenantID, &r.ScheduleID, &r.RunOn, &r.Period,
		&status, &r.LedgerRef, &amount, &r.FailureReason, &r.CreatedAt)
	if err != nil {
		return annuity.ScheduleRun{}, err
	}
	r.AmountKobo = money.Kobo(amount)
	r.Status = annuity.ScheduleRunStatus(status)
	return r, nil
}

// SaveRun upserts one schedule run (annuity.Repo), keyed
// (tenant, schedule_id, run_on): the first insert keeps created_at;
// later saves (the MarkPaid / MarkFailed terminal transitions) advance
// only the settle state — status + failure_reason — so a duplicate
// RecordRun write-through never shifts an already-terminal row
// backwards. The update is guarded on the stored row still being
// INITIATED (the engine state machine at the DB level).
func (r *AnnuityRepo) SaveRun(ctx context.Context, ru annuity.ScheduleRun) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, ru.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO withdrawal_schedule_run
				(tenant_id, schedule_id, run_on, period, status, ledger_ref,
				 amount_kobo, failure_reason, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (tenant_id, schedule_id, run_on) DO UPDATE SET
				status         = EXCLUDED.status,
				failure_reason = EXCLUDED.failure_reason,
				updated_at     = now()
			WHERE withdrawal_schedule_run.status = 'INITIATED'`,
			ru.TenantID, ru.ScheduleID, ru.RunOn, ru.Period, string(ru.Status),
			ru.LedgerRef, int64(ru.AmountKobo), nullString(ru.FailureReason), ru.CreatedAt)
		return err
	})
}

// LoadAll lists a tenant's quotes, schedules and runs for boot restore,
// oldest first.
func (r *AnnuityRepo) LoadAll(ctx context.Context, tenantID string) ([]annuity.AnnuityQuote, []annuity.Schedule, []annuity.ScheduleRun, error) {
	if r.nilDB() {
		return nil, nil, nil, nil
	}
	var quotes []annuity.AnnuityQuote
	var schedules []annuity.Schedule
	var runs []annuity.ScheduleRun
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		qrows, err := tx.QueryContext(ctx, `
			SELECT `+annuityQuoteCols+` FROM annuity_quote
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer qrows.Close()
		for qrows.Next() {
			q, err := scanAnnuityQuote(qrows)
			if err != nil {
				return err
			}
			quotes = append(quotes, q)
		}
		if err := qrows.Err(); err != nil {
			return err
		}
		srows, err := tx.QueryContext(ctx, `
			SELECT `+withdrawalScheduleCols+` FROM withdrawal_schedule
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer srows.Close()
		for srows.Next() {
			s, err := scanWithdrawalSchedule(srows)
			if err != nil {
				return err
			}
			schedules = append(schedules, s)
		}
		if err := srows.Err(); err != nil {
			return err
		}
		rrows, err := tx.QueryContext(ctx, `
			SELECT `+withdrawalScheduleRunCols+` FROM withdrawal_schedule_run
			WHERE tenant_id = $1 ORDER BY created_at, schedule_id, run_on`, tenantID)
		if err != nil {
			return err
		}
		defer rrows.Close()
		for rrows.Next() {
			ru, err := scanScheduleRun(rrows)
			if err != nil {
				return err
			}
			runs = append(runs, ru)
		}
		return rrows.Err()
	})
	return quotes, schedules, runs, err
}

// nullKobo maps a nullable *money.Kobo to a driver value (NULL when nil).
func nullKobo(v *money.Kobo) any {
	if v == nil {
		return nil
	}
	return int64(*v)
}

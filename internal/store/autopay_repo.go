package store

// Wave 13 (Track D, NFR-10): Postgres repository for the standing
// micro-debit (autopay) mandate register (internal/autopay). The engine
// keeps its fast in-memory maps and writes through to this repo on every
// mutation; on boot / lazy first-touch it rehydrates via LoadAll
// (autopay.Engine.Restore, DB-wins per plan/run). See
// db/migrations/0029_autopay.sql.
//
// The rows mirror the domain structs one-for-one: weekday/monthday are
// NULL-able (only WEEKLY / MONTHLY plans carry them respectively),
// last_run_at is NULL until the first settlement, and failure_reason is
// NULL while a run is not FAILED. Money is integer kobo (DA-03). A nil
// receiver (or nil DB) is a safe no-op, matching the platform's
// nil-safe repo convention.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/autopay"
	"github.com/munisp/pfaengine/internal/money"
)

// AutopayRepo persists autopay plans and runs in Postgres, tenant-scoped
// via WithTenant. It implements autopay.Repo.
type AutopayRepo struct{ db *DB }

// NewAutopayRepo returns the Postgres-backed autopay.Repo.
func NewAutopayRepo(db *DB) *AutopayRepo { return &AutopayRepo{db: db} }

// Compile-time check: AutopayRepo satisfies the engine contract.
var _ autopay.Repo = (*AutopayRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *AutopayRepo) nilDB() bool { return r == nil || r.db == nil }

// autopayPlanCols is the canonical column list for autopay_plan scans.
const autopayPlanCols = `tenant_id, id, member_id, amount_kobo, frequency,
	weekday, monthday, rail, rail_ref, status, next_run_on, last_run_at,
	fail_count, created_at, updated_at`

// scanAutopayPlan scans one autopay_plan row into an autopay.Plan.
func scanAutopayPlan(row interface{ Scan(...any) error }) (autopay.Plan, error) {
	var p autopay.Plan
	var amount int64
	var freq, status string
	var weekday, monthday sql.NullInt64
	var lastRunAt sql.NullTime
	err := row.Scan(&p.TenantID, &p.ID, &p.MemberID, &amount, &freq,
		&weekday, &monthday, &p.Rail, &p.RailRef, &status, &p.NextRunOn,
		&lastRunAt, &p.FailCount, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return autopay.Plan{}, err
	}
	p.AmountKobo = money.Kobo(amount)
	p.Frequency = autopay.Frequency(freq)
	p.Status = autopay.PlanStatus(status)
	if weekday.Valid {
		w := int(weekday.Int64)
		p.Weekday = &w
	}
	if monthday.Valid {
		m := int(monthday.Int64)
		p.Monthday = &m
	}
	if lastRunAt.Valid {
		at := lastRunAt.Time
		p.LastRunAt = &at
	}
	return p, nil
}

// autopayRunCols is the canonical column list for autopay_run scans.
const autopayRunCols = `tenant_id, plan_id, run_on, status, instant_ref,
	amount_kobo, COALESCE(failure_reason,''), created_at`

// scanAutopayRun scans one autopay_run row into an autopay.Run.
func scanAutopayRun(row interface{ Scan(...any) error }) (autopay.Run, error) {
	var r autopay.Run
	var amount int64
	var status string
	err := row.Scan(&r.TenantID, &r.PlanID, &r.RunOn, &status, &r.InstantRef,
		&amount, &r.FailureReason, &r.CreatedAt)
	if err != nil {
		return autopay.Run{}, err
	}
	r.AmountKobo = money.Kobo(amount)
	r.Status = autopay.RunStatus(status)
	return r, nil
}

// nullInt maps a nullable *int to a driver value (NULL when nil).
func nullInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

// SavePlan upserts one autopay plan (autopay.Repo), keyed (tenant, id):
// the first insert keeps created_at; later saves (pause/resume/cancel,
// schedule advance, fail_count / last_run_at transitions) update the
// mutable state.
func (r *AutopayRepo) SavePlan(ctx context.Context, p autopay.Plan) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, p.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO autopay_plan
				(tenant_id, id, member_id, amount_kobo, frequency, weekday,
				 monthday, rail, rail_ref, status, next_run_on, last_run_at,
				 fail_count, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				member_id    = EXCLUDED.member_id,
				amount_kobo  = EXCLUDED.amount_kobo,
				frequency    = EXCLUDED.frequency,
				weekday      = EXCLUDED.weekday,
				monthday     = EXCLUDED.monthday,
				rail         = EXCLUDED.rail,
				rail_ref     = EXCLUDED.rail_ref,
				status       = EXCLUDED.status,
				next_run_on  = EXCLUDED.next_run_on,
				last_run_at  = EXCLUDED.last_run_at,
				fail_count   = EXCLUDED.fail_count,
				updated_at   = now()`,
			p.TenantID, p.ID, p.MemberID, int64(p.AmountKobo), string(p.Frequency),
			nullInt(p.Weekday), nullInt(p.Monthday), p.Rail, p.RailRef,
			string(p.Status), p.NextRunOn, nullTimePtr(p.LastRunAt),
			p.FailCount, p.CreatedAt)
		return err
	})
}

// SaveRun upserts one autopay run (autopay.Repo), keyed
// (tenant, plan_id, run_on): the first insert keeps created_at; later
// saves (the MarkSettled / MarkFailed terminal transitions) advance only
// the settle state — status + failure_reason — so a duplicate RecordRun
// write-through never shifts an already-terminal row backwards. The
// update is guarded on the stored row still being INITIATED (the engine
// state machine at the DB level).
func (r *AutopayRepo) SaveRun(ctx context.Context, ru autopay.Run) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, ru.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO autopay_run
				(tenant_id, plan_id, run_on, status, instant_ref, amount_kobo,
				 failure_reason, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, plan_id, run_on) DO UPDATE SET
				status         = EXCLUDED.status,
				failure_reason = EXCLUDED.failure_reason,
				updated_at     = now()
			WHERE autopay_run.status = 'INITIATED'`,
			ru.TenantID, ru.PlanID, ru.RunOn, string(ru.Status), ru.InstantRef,
			int64(ru.AmountKobo), nullString(ru.FailureReason), ru.CreatedAt)
		return err
	})
}

// LoadAll lists a tenant's plans and runs for boot restore, oldest first.
func (r *AutopayRepo) LoadAll(ctx context.Context, tenantID string) ([]autopay.Plan, []autopay.Run, error) {
	if r.nilDB() {
		return nil, nil, nil
	}
	var plans []autopay.Plan
	var runs []autopay.Run
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		prows, err := tx.QueryContext(ctx, `
			SELECT `+autopayPlanCols+` FROM autopay_plan
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer prows.Close()
		for prows.Next() {
			p, err := scanAutopayPlan(prows)
			if err != nil {
				return err
			}
			plans = append(plans, p)
		}
		if err := prows.Err(); err != nil {
			return err
		}
		rrows, err := tx.QueryContext(ctx, `
			SELECT `+autopayRunCols+` FROM autopay_run
			WHERE tenant_id = $1 ORDER BY created_at, plan_id, run_on`, tenantID)
		if err != nil {
			return err
		}
		defer rrows.Close()
		for rrows.Next() {
			ru, err := scanAutopayRun(rrows)
			if err != nil {
				return err
			}
			runs = append(runs, ru)
		}
		return rrows.Err()
	})
	return plans, runs, err
}

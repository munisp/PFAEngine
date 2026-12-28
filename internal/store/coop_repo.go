package store

// Wave 33 (Track 2, NFR-10): Postgres repository for the union-anchored
// group micropension engine (internal/coop) — informal-sector market
// unions, okada/keke cooperatives and trade associations. The engine
// keeps its fast in-memory maps and writes through to this repo on every
// mutation; on boot / lazy first-touch it rehydrates via
// LoadUnions/LoadMembers/LoadRuns (coop.Engine.Restore, DB-wins per row).
// See db/migrations/0045_coop_unions.sql.
//
// coop_debit_run is WORM (0045 trigger): SaveRun is INSERT ... ON
// CONFLICT DO NOTHING keyed (tenant, union, member, week) — a repeat
// write is a no-op, and the trigger guarantees no UPDATE/DELETE can ever
// rewrite the money truth. coop_union / coop_member are mutable
// operational state (status transitions), like ispo_instrument in 0035.
//
// Money is integer kobo (DA-03). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"
	"time"

	"github.com/munisp/pfaengine/internal/coop"
	"github.com/munisp/pfaengine/internal/money"
)

// CoopRepo persists unions, rosters and WORM debit runs in Postgres,
// tenant-scoped via WithTenant. It implements coop.Repo.
type CoopRepo struct{ db *DB }

// NewCoopRepo returns the Postgres-backed coop.Repo.
func NewCoopRepo(db *DB) *CoopRepo { return &CoopRepo{db: db} }

// Compile-time check: CoopRepo satisfies the engine contract.
var _ coop.Repo = (*CoopRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *CoopRepo) nilDB() bool { return r == nil || r.db == nil }

// coopUnionCols is the canonical column list for coop_union scans.
const coopUnionCols = `tenant_id, id, name, COALESCE(sector,''), COALESCE(state,''),
	COALESCE(lga,''), COALESCE(admin_name,''), COALESCE(admin_phone,''),
	status, created_at, updated_at`

// scanCoopUnion scans one coop_union row.
func scanCoopUnion(row interface{ Scan(...any) error }) (coop.Union, error) {
	var u coop.Union
	err := row.Scan(&u.TenantID, &u.ID, &u.Name, &u.Sector, &u.State,
		&u.LGA, &u.AdminName, &u.AdminPhone, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	return u, err
}

// SaveUnion upserts one union (coop.Repo), keyed (tenant, id): the first
// insert keeps created_at; later saves (suspend / reactivate) update the
// mutable status.
func (r *CoopRepo) SaveUnion(ctx context.Context, u coop.Union) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, u.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO coop_union
				(tenant_id, id, name, sector, state, lga, admin_name,
				 admin_phone, status, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				name        = EXCLUDED.name,
				sector      = EXCLUDED.sector,
				state       = EXCLUDED.state,
				lga         = EXCLUDED.lga,
				admin_name  = EXCLUDED.admin_name,
				admin_phone = EXCLUDED.admin_phone,
				status      = EXCLUDED.status,
				updated_at  = now()`,
			u.TenantID, u.ID, u.Name, u.Sector, u.State, u.LGA,
			u.AdminName, u.AdminPhone, string(u.Status), u.CreatedAt)
		return err
	})
}

// LoadUnions lists a tenant's unions for boot restore, oldest first.
func (r *CoopRepo) LoadUnions(ctx context.Context, tenantID string) ([]coop.Union, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []coop.Union
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+coopUnionCols+` FROM coop_union
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			u, err := scanCoopUnion(rows)
			if err != nil {
				return err
			}
			out = append(out, u)
		}
		return rows.Err()
	})
	return out, err
}

// coopMemberCols is the canonical column list for coop_member scans.
const coopMemberCols = `tenant_id, union_id, member_ref, weekly_amount_kobo,
	status, joined_at, updated_at`

// scanCoopMember scans one coop_member row.
func scanCoopMember(row interface{ Scan(...any) error }) (coop.Member, error) {
	var m coop.Member
	var amount int64
	err := row.Scan(&m.TenantID, &m.UnionID, &m.MemberRef, &amount,
		&m.Status, &m.JoinedAt, &m.UpdatedAt)
	if err != nil {
		return coop.Member{}, err
	}
	m.WeeklyAmountKobo = money.Kobo(amount)
	return m, nil
}

// SaveMember upserts one roster member (coop.Repo), keyed
// (tenant, union, member_ref): the first insert keeps joined_at; later
// saves (pause / resume / exit) update the mutable status.
func (r *CoopRepo) SaveMember(ctx context.Context, m coop.Member) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, m.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO coop_member
				(tenant_id, union_id, member_ref, weekly_amount_kobo,
				 status, joined_at)
			VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (tenant_id, union_id, member_ref) DO UPDATE SET
				weekly_amount_kobo = EXCLUDED.weekly_amount_kobo,
				status             = EXCLUDED.status,
				updated_at         = now()`,
			m.TenantID, m.UnionID, m.MemberRef, int64(m.WeeklyAmountKobo),
			string(m.Status), m.JoinedAt)
		return err
	})
}

// LoadMembers lists a tenant's roster for boot restore, ordered by
// (union, member).
func (r *CoopRepo) LoadMembers(ctx context.Context, tenantID string) ([]coop.Member, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []coop.Member
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+coopMemberCols+` FROM coop_member
			WHERE tenant_id = $1 ORDER BY union_id, member_ref`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanCoopMember(rows)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// coopRunCols is the canonical column list for coop_debit_run scans.
const coopRunCols = `tenant_id, union_id, week_start, member_ref,
	amount_kobo, ledger_ref, status, COALESCE(reason,''), created_at`

// scanCoopRun scans one coop_debit_run row.
func scanCoopRun(row interface{ Scan(...any) error }) (coop.DebitRun, error) {
	var run coop.DebitRun
	var amount int64
	var weekStart time.Time
	err := row.Scan(&run.TenantID, &run.UnionID, &weekStart, &run.MemberRef,
		&amount, &run.LedgerRef, &run.Status, &run.Reason, &run.CreatedAt)
	if err != nil {
		return coop.DebitRun{}, err
	}
	run.AmountKobo = money.Kobo(amount)
	run.WeekStart = weekStart.UTC().Format("2006-01-02")
	return run, nil
}

// SaveRun appends one WORM debit run (coop.Repo). ON CONFLICT DO NOTHING
// on the (tenant, union, member, week) business key — a repeat write
// (idempotent re-run, crash-retry) is a silent no-op; the table's WORM
// trigger guarantees the recorded outcome is never rewritten.
func (r *CoopRepo) SaveRun(ctx context.Context, run coop.DebitRun) error {
	if r.nilDB() {
		return nil
	}
	weekStart, err := time.Parse("2006-01-02", run.WeekStart)
	if err != nil {
		return err
	}
	return r.db.WithTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO coop_debit_run
				(tenant_id, union_id, week_start, member_ref, amount_kobo,
				 ledger_ref, status, reason, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (tenant_id, union_id, member_ref, week_start) DO NOTHING`,
			run.TenantID, run.UnionID, weekStart, run.MemberRef,
			int64(run.AmountKobo), run.LedgerRef, string(run.Status),
			run.Reason, run.CreatedAt)
		return err
	})
}

// LoadRuns lists a tenant's debit runs for boot restore, ordered by
// (union, week, member).
func (r *CoopRepo) LoadRuns(ctx context.Context, tenantID string) ([]coop.DebitRun, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []coop.DebitRun
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+coopRunCols+` FROM coop_debit_run
			WHERE tenant_id = $1 ORDER BY union_id, week_start, member_ref`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanCoopRun(rows)
			if err != nil {
				return err
			}
			out = append(out, run)
		}
		return rows.Err()
	})
	return out, err
}

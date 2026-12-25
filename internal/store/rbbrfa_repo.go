package store

// Wave 15 (Track A, NFR-10): Postgres repository for the Retirement
// Benefits Bond Redemption Fund Account module (internal/rbbrfa). The
// engine keeps its fast in-memory maps and writes through to this repo on
// every mutation; on boot / lazy first-touch it rehydrates via LoadAll
// (rbbrfa.Engine.Restore, DB-wins per id). See db/migrations/0033_rbbrfa.sql.
//
// Money is integer kobo (DA-03). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/rbbrfa"
)

// RBBRFARepo persists bond funds, allocations and redemptions in
// Postgres, tenant-scoped via WithTenant. It implements rbbrfa.Repo.
type RBBRFARepo struct{ db *DB }

// NewRBBRFARepo returns the Postgres-backed rbbrfa.Repo.
func NewRBBRFARepo(db *DB) *RBBRFARepo { return &RBBRFARepo{db: db} }

// Compile-time check: RBBRFARepo satisfies the engine contract.
var _ rbbrfa.Repo = (*RBBRFARepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *RBBRFARepo) nilDB() bool { return r == nil || r.db == nil }

// SaveFund upserts one bond fund keyed (tenant, employer). status and
// closed_at are the only mutable columns (OPEN -> CLOSED at zero balance,
// engine-enforced); opened_at is kept from the first insert.
func (r *RBBRFARepo) SaveFund(ctx context.Context, f rbbrfa.Fund) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, f.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO bond_fund (tenant_id, employer_id, status, opened_at, closed_at)
			VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (tenant_id, employer_id) DO UPDATE SET
				status    = EXCLUDED.status,
				closed_at = EXCLUDED.closed_at`,
			f.TenantID, f.EmployerID, string(f.Status), f.OpenedAt,
			nullTimePtr(f.ClosedAt))
		return err
	})
}

// SaveAllocation upserts one allocation keyed (tenant, id). Allocations
// are immutable money-in events, so the upsert is insert-only in
// practice; the unique (tenant_id, ref) index backstops the engine's
// idempotency-by-ref.
func (r *RBBRFARepo) SaveAllocation(ctx context.Context, a rbbrfa.Allocation) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, a.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO bond_allocation
				(tenant_id, id, employer_id, source, amount_kobo, allocated_at, ref, ledger_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				source       = EXCLUDED.source,
				amount_kobo  = EXCLUDED.amount_kobo,
				allocated_at = EXCLUDED.allocated_at,
				ref          = EXCLUDED.ref,
				ledger_ref   = EXCLUDED.ledger_ref`,
			a.TenantID, a.ID, a.EmployerID, string(a.Source), int64(a.AmountKobo),
			a.AllocatedAt, a.Ref, a.LedgerRef)
		return err
	})
}

// SaveRedemption upserts one redemption keyed (tenant, id). Redemptions
// are immutable money-out events (insert-only in practice).
func (r *RBBRFARepo) SaveRedemption(ctx context.Context, rd rbbrfa.Redemption) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, rd.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO bond_redemption
				(tenant_id, id, employer_id, member_id, accrued_right_ref,
				 amount_kobo, redeemed_at, ledger_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				member_id         = EXCLUDED.member_id,
				accrued_right_ref = EXCLUDED.accrued_right_ref,
				amount_kobo       = EXCLUDED.amount_kobo,
				redeemed_at       = EXCLUDED.redeemed_at,
				ledger_ref        = EXCLUDED.ledger_ref`,
			rd.TenantID, rd.ID, rd.EmployerID, rd.MemberID, rd.AccruedRightRef,
			int64(rd.AmountKobo), rd.RedeemedAt, rd.LedgerRef)
		return err
	})
}

// LoadAll lists a tenant's funds, allocations and redemptions for boot
// restore, oldest first (the engine's DB-wins Restore consumes this).
func (r *RBBRFARepo) LoadAll(ctx context.Context, tenantID string) ([]rbbrfa.Fund, []rbbrfa.Allocation, []rbbrfa.Redemption, error) {
	if r.nilDB() {
		return nil, nil, nil, nil
	}
	var funds []rbbrfa.Fund
	var allocs []rbbrfa.Allocation
	var redeems []rbbrfa.Redemption
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT tenant_id, employer_id, status, opened_at, closed_at
			FROM bond_fund WHERE tenant_id = $1 ORDER BY opened_at, employer_id`, tenantID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var f rbbrfa.Fund
			var status string
			var closedAt sql.NullTime
			if err := rows.Scan(&f.TenantID, &f.EmployerID, &status, &f.OpenedAt, &closedAt); err != nil {
				rows.Close()
				return err
			}
			f.Status = rbbrfa.FundStatus(status)
			if closedAt.Valid {
				at := closedAt.Time
				f.ClosedAt = &at
			}
			funds = append(funds, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		arows, err := tx.QueryContext(ctx, `
			SELECT tenant_id, id, employer_id, source, amount_kobo, allocated_at, ref, ledger_ref
			FROM bond_allocation WHERE tenant_id = $1 ORDER BY allocated_at, id`, tenantID)
		if err != nil {
			return err
		}
		for arows.Next() {
			var a rbbrfa.Allocation
			var source string
			var amount int64
			if err := arows.Scan(&a.TenantID, &a.ID, &a.EmployerID, &source, &amount,
				&a.AllocatedAt, &a.Ref, &a.LedgerRef); err != nil {
				arows.Close()
				return err
			}
			a.Source = rbbrfa.AllocationSource(source)
			a.AmountKobo = money.Kobo(amount)
			allocs = append(allocs, a)
		}
		arows.Close()
		if err := arows.Err(); err != nil {
			return err
		}

		rrows, err := tx.QueryContext(ctx, `
			SELECT tenant_id, id, employer_id, member_id, accrued_right_ref,
			       amount_kobo, redeemed_at, ledger_ref
			FROM bond_redemption WHERE tenant_id = $1 ORDER BY redeemed_at, id`, tenantID)
		if err != nil {
			return err
		}
		for rrows.Next() {
			var rd rbbrfa.Redemption
			var amount int64
			if err := rrows.Scan(&rd.TenantID, &rd.ID, &rd.EmployerID, &rd.MemberID,
				&rd.AccruedRightRef, &amount, &rd.RedeemedAt, &rd.LedgerRef); err != nil {
				rrows.Close()
				return err
			}
			rd.AmountKobo = money.Kobo(amount)
			redeems = append(redeems, rd)
		}
		rrows.Close()
		return rrows.Err()
	})
	return funds, allocs, redeems, err
}

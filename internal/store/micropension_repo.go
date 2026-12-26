package store

// Wave 13 (Track B, NFR-10 durability): Postgres repository for the PPP
// contingent-withdrawal SLA register (internal/micropension). The engine
// keeps its in-memory withdrawal records on the account; the member-svc
// routes write through to this repo so the 24-hour payout SLA evidence
// (requested_at / due_at / paid_at / breach) survives restarts and is
// auditable. See db/migrations/0027_child_rsa.sql
// (micropension_withdrawal table). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// MicropensionWithdrawal is one durable contingent-withdrawal SLA row.
type MicropensionWithdrawal struct {
	ID          string     `json:"id"`
	TenantID    string     `json:"tenant_id"`
	PersonID    string     `json:"person_id"`
	Amount      money.Kobo `json:"amount_kobo"`
	RequestedAt time.Time  `json:"requested_at"`
	DueAt       time.Time  `json:"due_at"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
	Breach      bool       `json:"breach"`
	// DeviceID is the OPTIONAL opaque client device id captured at the
	// withdrawal request (Wave 26, migration 0042) — the withdrawal leg
	// is where A5 account-takeover strikes, so it is the member-facing
	// money path that honestly carries device context. '' when the
	// client omits it (fail-open; NULL on pre-Wave-26 rows).
	DeviceID string `json:"device_id,omitempty"`
}

// MicropensionRepo persists contingent-withdrawal SLA rows in Postgres,
// tenant-scoped via WithTenant.
type MicropensionRepo struct{ db *DB }

// NewMicropensionRepo returns the Postgres-backed micropension
// withdrawal repo.
func NewMicropensionRepo(db *DB) *MicropensionRepo { return &MicropensionRepo{db: db} }

func (r *MicropensionRepo) nilDB() bool { return r == nil || r.db == nil }

// SaveWithdrawal upserts one withdrawal SLA row (insert-once semantics:
// the request clock is written on first insert; only the settle state —
// paid_at, breach — advances on re-save, guarded on the stored row still
// being unpaid so a settled row can never flip back).
func (r *MicropensionRepo) SaveWithdrawal(ctx context.Context, w MicropensionWithdrawal) error {
	if r.nilDB() {
		return nil
	}
	var paidAt any
	if w.PaidAt != nil {
		paidAt = *w.PaidAt
	}
	return r.db.WithTenant(ctx, w.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO micropension_withdrawal
				(id, tenant_id, person_id, amount_kobo, requested_at, due_at, paid_at, breach, device_id)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (id) DO UPDATE SET
				paid_at = EXCLUDED.paid_at,
				breach  = EXCLUDED.breach
			WHERE micropension_withdrawal.paid_at IS NULL`,
			w.ID, w.TenantID, w.PersonID, int64(w.Amount),
			w.RequestedAt, w.DueAt, paidAt, w.Breach, nullString(w.DeviceID))
		return err
	})
}

// LoadWithdrawals lists a tenant's withdrawal SLA rows (boot warm-up /
// report cross-check), oldest first.
func (r *MicropensionRepo) LoadWithdrawals(ctx context.Context, tenantID string) ([]MicropensionWithdrawal, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []MicropensionWithdrawal
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, person_id, amount_kobo, requested_at, due_at, paid_at, breach,
				COALESCE(device_id,'')
			FROM micropension_withdrawal WHERE tenant_id = $1
			ORDER BY requested_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w MicropensionWithdrawal
			var amount int64
			var paidAt sql.NullTime
			if err := rows.Scan(&w.ID, &w.TenantID, &w.PersonID, &amount,
				&w.RequestedAt, &w.DueAt, &paidAt, &w.Breach, &w.DeviceID); err != nil {
				return err
			}
			w.Amount = money.Kobo(amount)
			if paidAt.Valid {
				at := paidAt.Time
				w.PaidAt = &at
			}
			out = append(out, w)
		}
		return rows.Err()
	})
	return out, err
}

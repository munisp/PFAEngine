package store

// Wave 11 (Track A, NFR-10): Postgres repository for the G9 instant
// PPP/VC top-up store (internal/contribution InstantStore). The store
// keeps its fast in-memory maps and writes through to this repo on every
// Put/Settle; on boot it rehydrates via LoadAll
// (InstantStore.Restore, DB-wins per reference). See
// db/migrations/0022_instant_topup.sql.
//
// The row mirrors the InstantTopup domain fields one-for-one plus the
// persistence anchors (idempotency key, last applied event id); money
// is integer kobo (DA-03). A nil receiver (or nil DB) is a safe no-op,
// matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/money"
)

// InstantRepo persists instant top-ups in Postgres, tenant-scoped via
// WithTenant. It implements contribution.InstantRepo.
type InstantRepo struct{ db *DB }

// NewInstantRepo returns the Postgres-backed contribution.InstantRepo.
func NewInstantRepo(db *DB) *InstantRepo { return &InstantRepo{db: db} }

// Compile-time check: InstantRepo satisfies the store contract.
var _ contribution.InstantRepo = (*InstantRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *InstantRepo) nilDB() bool { return r == nil || r.db == nil }

// instantCols is the canonical column list for instant_topup scans.
const instantCols = `tenant_id, reference, member_id, rail,
	COALESCE(session_id,''), amount_kobo, status, efcc_reportable,
	idempotency_key, COALESCE(event_id,''), COALESCE(reason,''),
	settled_at, created_at, COALESCE(device_id,'')`

// scanInstant scans one instant_topup row into an InstantRecord.
func scanInstant(row interface{ Scan(...any) error }) (contribution.InstantRecord, error) {
	var rec contribution.InstantRecord
	var status string
	var amount int64
	var settledAt sql.NullTime
	err := row.Scan(&rec.Topup.TenantID, &rec.Topup.Reference, &rec.Topup.MemberID,
		&rec.Topup.Rail, &rec.SessionID, &amount, &status, &rec.Topup.EFCCReportable,
		&rec.IdempotencyKey, &rec.EventID, &rec.Topup.FailureReason,
		&settledAt, &rec.Topup.InitiatedAt, &rec.Topup.DeviceID)
	if err != nil {
		return contribution.InstantRecord{}, err
	}
	rec.Topup.Amount = money.Kobo(amount)
	rec.Topup.Status = contribution.InstantStatus(status)
	if settledAt.Valid {
		at := settledAt.Time
		rec.Topup.SettledAt = &at
	}
	return rec, nil
}

// Save upserts one instant top-up (contribution.InstantRepo), keyed
// (tenant, reference): the first insert keeps created_at and the
// idempotency key; a later save (the Settle transition) advances only
// the settle state — status, event id, reason, settled_at — so the
// replay triple from initiation is never clobbered. The update is
// guarded on the stored row still being PENDING (the InstantStore state
// machine at the DB level): a duplicate Put write-through — or any
// re-save racing a settled row — can never flip a terminal record back.
func (r *InstantRepo) Save(ctx context.Context, rec contribution.InstantRecord) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, rec.Topup.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO instant_topup
				(tenant_id, reference, member_id, rail, session_id, amount_kobo,
				 status, efcc_reportable, idempotency_key, event_id, reason,
				 settled_at, created_at, device_id)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (tenant_id, reference) DO UPDATE SET
				status       = EXCLUDED.status,
				event_id     = COALESCE(EXCLUDED.event_id, instant_topup.event_id),
				reason       = EXCLUDED.reason,
				settled_at   = EXCLUDED.settled_at,
				device_id    = COALESCE(instant_topup.device_id, EXCLUDED.device_id),
				updated_at   = now()
			WHERE instant_topup.status = 'PENDING'`,
			rec.Topup.TenantID, rec.Topup.Reference, rec.Topup.MemberID,
			rec.Topup.Rail, nullString(rec.SessionID), int64(rec.Topup.Amount),
			string(rec.Topup.Status), rec.Topup.EFCCReportable, rec.IdempotencyKey,
			nullString(rec.EventID), nullString(rec.Topup.FailureReason),
			nullTimePtr(rec.Topup.SettledAt), rec.Topup.InitiatedAt,
			nullString(rec.Topup.DeviceID))
		return err
	})
}

// GetByReference returns the record under a rail reference (the
// webhook/recon anchor); found=false when absent.
func (r *InstantRepo) GetByReference(ctx context.Context, tenantID, reference string) (contribution.InstantRecord, bool, error) {
	if r.nilDB() {
		return contribution.InstantRecord{}, false, nil
	}
	var rec contribution.InstantRecord
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		rec, err = scanInstant(tx.QueryRowContext(ctx, `
			SELECT `+instantCols+` FROM instant_topup
			WHERE tenant_id = $1 AND reference = $2`, tenantID, reference))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return contribution.InstantRecord{}, false, nil
	}
	if err != nil {
		return contribution.InstantRecord{}, false, err
	}
	return rec, true, nil
}

// GetByIdempotencyKey returns the record for the idempotency triple
// (member + amount + key), matching InstantStore.Get semantics;
// found=false when absent. An empty key never matches (no-key top-ups
// are not replay-protected).
func (r *InstantRepo) GetByIdempotencyKey(ctx context.Context, memberID string, amount money.Kobo, key string) (contribution.InstantRecord, bool, error) {
	if r.nilDB() || key == "" {
		return contribution.InstantRecord{}, false, nil
	}
	var rec contribution.InstantRecord
	// The replay triple is not tenant-scoped (matching the in-memory
	// idemKey), so the lookup runs without a pinned tenant.
	err := func() error {
		var err error
		rec, err = scanInstant(r.db.sql.QueryRowContext(ctx, `
			SELECT `+instantCols+` FROM instant_topup
			WHERE member_id = $1 AND amount_kobo = $2 AND idempotency_key = $3
			ORDER BY created_at, reference LIMIT 1`, memberID, int64(amount), key))
		return err
	}()
	if errors.Is(err, sql.ErrNoRows) {
		return contribution.InstantRecord{}, false, nil
	}
	if err != nil {
		return contribution.InstantRecord{}, false, err
	}
	return rec, true, nil
}

// LoadAll lists a tenant's records for boot restore, oldest first.
func (r *InstantRepo) LoadAll(ctx context.Context, tenantID string) ([]contribution.InstantRecord, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []contribution.InstantRecord
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+instantCols+` FROM instant_topup
			WHERE tenant_id = $1 ORDER BY created_at, reference`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanInstant(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// nullTimePtr maps a nil *time.Time to NULL (PENDING top-ups carry no
// settled_at).
func nullTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

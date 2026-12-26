package store

// Wave 26 (ML-A5-H9 §6 device-context gap): Postgres repository for the
// member_device registry (db/migrations/0042_device_capture.sql).
//
// The registry anchors the "device familiarity" features honestly: the
// member-facing money routes (instant top-up, micropension withdrawal,
// autopay plan registration) touch it whenever the client supplies the
// OPTIONAL opaque device id (X-Device-ID header or device_id body
// field — never required, fail-open on missing). first_seen is the
// device-tenure anchor and is monotonic at the DB level (LEAST on
// upsert) so a replayed, delayed, or backfilled observation can never
// rewind a device's tenure; last_seen advances (GREATEST).
//
// PRIVACY: the registry stores only the opaque client-generated id — no
// hardware ids, no PII (see the migration header for the full stance).
//
// A nil receiver (or nil DB) is a safe no-op, matching the platform's
// nil-safe repo convention.

import (
	"context"
	"database/sql"
	"time"
)

// MemberDevice is one durable member_device row: the first/last-seen
// anchors for one (tenant, member, device) edge.
type MemberDevice struct {
	TenantID  string    `json:"tenant_id"`
	MemberID  string    `json:"member_id"`
	DeviceID  string    `json:"device_id"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// DeviceRepo persists member_device rows in Postgres, tenant-scoped via
// WithTenant.
type DeviceRepo struct{ db *DB }

// NewDeviceRepo returns the Postgres-backed device registry repo.
func NewDeviceRepo(db *DB) *DeviceRepo { return &DeviceRepo{db: db} }

func (r *DeviceRepo) nilDB() bool { return r == nil || r.db == nil }

// Touch records one observation of (member, device) at time `at`:
// first_seen keeps the EARLIEST observation (LEAST — the tenure anchor
// never advances, so a replayed touch can never reset an old device's
// tenure to now; a delayed earlier sighting honestly regresses it),
// last_seen keeps the LATEST (GREATEST). An empty memberID or deviceID
// is a no-op: capture is fail-open and a missing id must never create a
// row.
func (r *DeviceRepo) Touch(ctx context.Context, tenantID, memberID, deviceID string, at time.Time) error {
	if r.nilDB() || memberID == "" || deviceID == "" {
		return nil
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO member_device (tenant_id, member_id, device_id, first_seen, last_seen)
			VALUES ($1,$2,$3,$4,$4)
			ON CONFLICT (tenant_id, member_id, device_id) DO UPDATE SET
				first_seen = LEAST(member_device.first_seen, EXCLUDED.first_seen),
				last_seen  = GREATEST(member_device.last_seen, EXCLUDED.last_seen),
				updated_at = now()`,
			tenantID, memberID, deviceID, at.UTC())
		return err
	})
}

// LoadMember lists one member's device anchors (feature/extract
// cross-check), oldest first_seen first.
func (r *DeviceRepo) LoadMember(ctx context.Context, tenantID, memberID string) ([]MemberDevice, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []MemberDevice
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT tenant_id, member_id, device_id, first_seen, last_seen
			FROM member_device WHERE tenant_id = $1 AND member_id = $2
			ORDER BY first_seen, device_id`, tenantID, memberID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d MemberDevice
			if err := rows.Scan(&d.TenantID, &d.MemberID, &d.DeviceID,
				&d.FirstSeen, &d.LastSeen); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

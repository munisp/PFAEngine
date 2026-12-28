package store

// Wave 33 (Track 4, NFR-10): Postgres repository for the diaspora
// remittance-to-pension rail (internal/diaspora.Rail — sponsors, consent
// links, WORM remittances, schedules). The engine keeps its fast
// in-memory maps and writes through to this repo on every mutation; on
// boot / lazy first-touch it rehydrates via the Load* methods
// (diaspora.Rail.Restore, DB-wins per row). See db/migrations/0047_diaspora.sql.
//
// Money is integer minor units (DA-03): FCY cents/pence, NGN kobo, FX
// rate micros. The migration's guard triggers freeze every money and
// identity column — the upserts below deliberately update only the
// mutable status/consent/schedule-watermark columns. A nil receiver (or
// nil DB) is a safe no-op, matching the platform's nil-safe repo
// convention.

import (
	"context"
	"database/sql"
	"time"

	"github.com/munisp/pfaengine/internal/diaspora"
	"github.com/munisp/pfaengine/internal/money"
)

// DiasporaRepo persists the diaspora rail in Postgres, tenant-scoped via
// WithTenant. It implements diaspora.RailRepo.
type DiasporaRepo struct{ db *DB }

// NewDiasporaRepo returns the Postgres-backed diaspora.RailRepo.
func NewDiasporaRepo(db *DB) *DiasporaRepo { return &DiasporaRepo{db: db} }

// Compile-time check: DiasporaRepo satisfies the rail's durable contract.
var _ diaspora.RailRepo = (*DiasporaRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *DiasporaRepo) nilDB() bool { return r == nil || r.db == nil }

// diasporaDate renders a date-only time for a DATE column ("" when zero).
func diasporaDate(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format("2006-01-02")
}

// diasporaDatePtr renders an optional date (nil when nil).
func diasporaDatePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format("2006-01-02")
}

// ---- sponsors ------------------------------------------------------------

const diasporaSponsorCols = `tenant_id, id, full_name, country, email,
	COALESCE(id_doc_ref,''), status, created_at`

func scanDiasporaSponsor(row interface{ Scan(...any) error }) (diaspora.Sponsor, error) {
	var s diaspora.Sponsor
	err := row.Scan(&s.TenantID, &s.ID, &s.FullName, &s.Country, &s.Email,
		&s.IDDocRef, &s.Status, &s.CreatedAt)
	return s, err
}

// SaveSponsor upserts one sponsor keyed (tenant, id): the first insert
// keeps the identity payload; later saves (activate/suspend) update only
// status — the guard trigger rejects anything else.
func (r *DiasporaRepo) SaveSponsor(ctx context.Context, s diaspora.Sponsor) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, s.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO diaspora_sponsor
				(tenant_id, id, full_name, country, email, id_doc_ref,
				 status, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				status     = EXCLUDED.status,
				updated_at = now()`,
			s.TenantID, s.ID, s.FullName, s.Country, s.Email,
			s.IDDocRef, string(s.Status), s.CreatedAt)
		return err
	})
}

// LoadSponsors lists a tenant's sponsors for boot restore, oldest first.
func (r *DiasporaRepo) LoadSponsors(ctx context.Context, tenantID string) ([]diaspora.Sponsor, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []diaspora.Sponsor
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+diasporaSponsorCols+` FROM diaspora_sponsor
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			s, err := scanDiasporaSponsor(rows)
			if err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	return out, err
}

// ---- consent links -------------------------------------------------------

const diasporaLinkCols = `tenant_id, id, sponsor_id, beneficiary_rsa,
	consent_status, consent_at, created_at`

func scanDiasporaLink(row interface{ Scan(...any) error }) (diaspora.Link, error) {
	var l diaspora.Link
	var consentAt sql.NullTime
	err := row.Scan(&l.TenantID, &l.ID, &l.SponsorID, &l.BeneficiaryRSA,
		&l.Consent, &consentAt, &l.CreatedAt)
	if err != nil {
		return diaspora.Link{}, err
	}
	if consentAt.Valid {
		t := consentAt.Time
		l.ConsentAt = &t
	}
	return l, nil
}

// SaveLink upserts one consent link keyed (tenant, id): only the consent
// lifecycle columns are mutable (guard trigger).
func (r *DiasporaRepo) SaveLink(ctx context.Context, l diaspora.Link) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, l.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO diaspora_link
				(tenant_id, id, sponsor_id, beneficiary_rsa,
				 consent_status, consent_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				consent_status = EXCLUDED.consent_status,
				consent_at     = EXCLUDED.consent_at,
				updated_at     = now()`,
			l.TenantID, l.ID, l.SponsorID, l.BeneficiaryRSA,
			string(l.Consent), nullTimePtr(l.ConsentAt), l.CreatedAt)
		return err
	})
}

// LoadLinks lists a tenant's links for boot restore, oldest first.
func (r *DiasporaRepo) LoadLinks(ctx context.Context, tenantID string) ([]diaspora.Link, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []diaspora.Link
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+diasporaLinkCols+` FROM diaspora_link
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanDiasporaLink(rows)
			if err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	return out, err
}

// ---- remittances (WORM money truth) --------------------------------------

const diasporaRemittanceCols = `tenant_id, id, sponsor_id, link_id,
	beneficiary_rsa, currency, amount_cents, fx_rate_micros, ngn_kobo,
	ledger_ref, status, COALESCE(schedule_id,''),
	COALESCE(to_char(due_date,'YYYY-MM-DD'),''), COALESCE(ledger_entry_id,''),
	created_at, settled_at`

func scanDiasporaRemittance(row interface{ Scan(...any) error }) (diaspora.Remittance, error) {
	var rem diaspora.Remittance
	var cents, micros, kobo int64
	var settledAt sql.NullTime
	err := row.Scan(&rem.TenantID, &rem.ID, &rem.SponsorID, &rem.LinkID,
		&rem.BeneficiaryRSA, &rem.Currency, &cents, &micros, &kobo,
		&rem.LedgerRef, &rem.Status, &rem.ScheduleID, &rem.DueDate,
		&rem.LedgerEntryID, &rem.CreatedAt, &settledAt)
	if err != nil {
		return diaspora.Remittance{}, err
	}
	rem.AmountCents, rem.FXRateMicros = cents, micros
	rem.NGNKobo = money.Kobo(kobo)
	if settledAt.Valid {
		t := settledAt.Time
		rem.SettledAt = &t
	}
	return rem, nil
}

// SaveRemittance upserts one remittance keyed (tenant, id): the first
// insert records the money truth; later saves (settle/fail/refund)
// update only status / ledger_entry_id / settled_at — the money columns
// are frozen by the guard trigger and DELETE is blocked outright.
func (r *DiasporaRepo) SaveRemittance(ctx context.Context, rem diaspora.Remittance) error {
	if r.nilDB() {
		return nil
	}
	var scheduleID, dueDate any
	if rem.ScheduleID != "" {
		scheduleID = rem.ScheduleID
	}
	if rem.DueDate != "" {
		dueDate = rem.DueDate
	}
	return r.db.WithTenant(ctx, rem.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO diaspora_remittance
				(tenant_id, id, sponsor_id, link_id, beneficiary_rsa,
				 currency, amount_cents, fx_rate_micros, ngn_kobo,
				 ledger_ref, status, schedule_id, due_date,
				 ledger_entry_id, created_at, settled_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				status          = EXCLUDED.status,
				ledger_entry_id = EXCLUDED.ledger_entry_id,
				settled_at      = EXCLUDED.settled_at,
				updated_at      = now()`,
			rem.TenantID, rem.ID, rem.SponsorID, rem.LinkID,
			rem.BeneficiaryRSA, rem.Currency, rem.AmountCents,
			rem.FXRateMicros, int64(rem.NGNKobo), rem.LedgerRef,
			string(rem.Status), scheduleID, dueDate, rem.LedgerEntryID,
			rem.CreatedAt, nullTimePtr(rem.SettledAt))
		return err
	})
}

// LoadRemittances lists a tenant's remittances for boot restore, oldest
// first.
func (r *DiasporaRepo) LoadRemittances(ctx context.Context, tenantID string) ([]diaspora.Remittance, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []diaspora.Remittance
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+diasporaRemittanceCols+` FROM diaspora_remittance
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rem, err := scanDiasporaRemittance(rows)
			if err != nil {
				return err
			}
			out = append(out, rem)
		}
		return rows.Err()
	})
	return out, err
}

// ---- schedules -----------------------------------------------------------

const diasporaScheduleCols = `tenant_id, id, sponsor_id, link_id,
	beneficiary_rsa, currency, amount_cents, cadence, active, next_run,
	last_run_date, created_at`

func scanDiasporaSchedule(row interface{ Scan(...any) error }) (diaspora.Schedule, error) {
	var sc diaspora.Schedule
	var cents int64
	var nextRun time.Time
	var lastRun sql.NullTime
	err := row.Scan(&sc.TenantID, &sc.ID, &sc.SponsorID, &sc.LinkID,
		&sc.BeneficiaryRSA, &sc.Currency, &cents, &sc.Cadence, &sc.Active,
		&nextRun, &lastRun, &sc.CreatedAt)
	if err != nil {
		return diaspora.Schedule{}, err
	}
	sc.AmountCents = cents
	sc.NextRun = nextRun.UTC()
	if lastRun.Valid {
		t := lastRun.Time.UTC()
		sc.LastRunDate = &t
	}
	return sc, nil
}

// SaveSchedule upserts one schedule keyed (tenant, id): funding terms are
// frozen (guard trigger); only active / next_run / last_run_date move.
func (r *DiasporaRepo) SaveSchedule(ctx context.Context, sc diaspora.Schedule) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, sc.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO diaspora_schedule
				(tenant_id, id, sponsor_id, link_id, beneficiary_rsa,
				 currency, amount_cents, cadence, active, next_run,
				 last_run_date, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				active        = EXCLUDED.active,
				next_run      = EXCLUDED.next_run,
				last_run_date = EXCLUDED.last_run_date,
				updated_at    = now()`,
			sc.TenantID, sc.ID, sc.SponsorID, sc.LinkID, sc.BeneficiaryRSA,
			sc.Currency, sc.AmountCents, sc.Cadence, sc.Active,
			diasporaDate(sc.NextRun), diasporaDatePtr(sc.LastRunDate), sc.CreatedAt)
		return err
	})
}

// LoadSchedules lists a tenant's schedules for boot restore, by id.
func (r *DiasporaRepo) LoadSchedules(ctx context.Context, tenantID string) ([]diaspora.Schedule, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []diaspora.Schedule
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+diasporaScheduleCols+` FROM diaspora_schedule
			WHERE tenant_id = $1 ORDER BY id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			sc, err := scanDiasporaSchedule(rows)
			if err != nil {
				return err
			}
			out = append(out, sc)
		}
		return rows.Err()
	})
	return out, err
}

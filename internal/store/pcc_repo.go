package store

// Wave 12 (Track A, NFR-10): Postgres repository for the PenCom Pension
// Clearance Certificate (PCC) engine (internal/pcc). The engine keeps
// its fast in-memory maps and writes through to this repo on every
// mutation; on boot / first touch per tenant it rehydrates via LoadAll
// (Engine.Restore, DB-wins per application id). See
// db/migrations/0024_pcc.sql.
//
// The row mirrors the pcc.Application domain fields one-for-one
// (evidence is the JSONB pack payload); money is integer kobo (DA-03).
// A nil receiver (or nil DB) is a safe no-op, matching the platform's
// nil-safe repo convention.
//
// Immutability of the certificate of record: the table is deliberately
// NOT a WORM table (working-state rows are mutable through
// DRAFT/EVIDENCE_READY/SUBMITTED), but the upsert below is guarded so a
// stored ISSUED row can never be rewritten — the ONLY permitted
// transition is ISSUED -> EXPIRED (status flip only; cert_ref/issued_at/
// expires_at must be carried through unchanged), mirroring the engine's
// no-update-path rule without a trigger. REJECTED/EXPIRED rows are
// terminal and reject every update.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/pcc"
)

// PCCRepo persists PCC applications in Postgres, tenant-scoped via
// WithTenant. It implements pcc.Repo.
type PCCRepo struct{ db *DB }

// NewPCCRepo returns the Postgres-backed pcc.Repo.
func NewPCCRepo(db *DB) *PCCRepo { return &PCCRepo{db: db} }

// Compile-time check: PCCRepo satisfies the store contract.
var _ pcc.Repo = (*PCCRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *PCCRepo) nilDB() bool { return r == nil || r.db == nil }

// pccCols is the canonical column list for pcc_application scans.
const pccCols = `tenant_id, id, employer_id, period_year, status,
	contributions_clear, group_life_valid, penalties_outstanding_kobo,
	evidence, COALESCE(submitted_by,''), submitted_at,
	COALESCE(reviewed_by,''), reviewed_at,
	COALESCE(cert_ref,''), issued_at, expires_at,
	COALESCE(notes,''), created_at, updated_at`

// scanPCC scans one pcc_application row into a pcc.Application.
func scanPCC(row interface{ Scan(...any) error }) (pcc.Application, error) {
	var app pcc.Application
	var status string
	var penalties int64
	var evidence []byte
	var submittedAt, reviewedAt, issuedAt, expiresAt sql.NullTime
	err := row.Scan(&app.TenantID, &app.ID, &app.EmployerID, &app.PeriodYear, &status,
		&app.ContributionsClear, &app.GroupLifeValid, &penalties,
		&evidence, &app.SubmittedBy, &submittedAt,
		&app.ReviewedBy, &reviewedAt,
		&app.CertRef, &issuedAt, &expiresAt,
		&app.Notes, &app.CreatedAt, &app.UpdatedAt)
	if err != nil {
		return pcc.Application{}, err
	}
	app.Status = pcc.Status(status)
	app.PenaltiesOutstanding = money.Kobo(penalties)
	if len(evidence) > 0 {
		var ev pcc.Evidence
		if err := json.Unmarshal(evidence, &ev); err != nil {
			return pcc.Application{}, err
		}
		app.Evidence = &ev
	}
	app.SubmittedAt = timePtr(submittedAt)
	app.ReviewedAt = timePtr(reviewedAt)
	app.IssuedAt = timePtr(issuedAt)
	app.ExpiresAt = timePtr(expiresAt)
	return app, nil
}

// timePtr maps a nullable timestamp to *time.Time.
func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// evidenceJSON marshals the pack; a nil pack stores NULL (the
// application has not been refreshed yet).
func evidenceJSON(ev *pcc.Evidence) any {
	if ev == nil {
		return nil
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return nil
	}
	return b
}

// Save upserts one application (pcc.Repo), keyed (tenant, id). The
// conflict update is guarded on the stored row's status (the engine
// state machine at the DB level): working-state rows
// (DRAFT/EVIDENCE_READY/SUBMITTED) update freely; a stored ISSUED row
// accepts ONLY the expire transition (EXCLUDED row carries the same
// cert_ref/issued_at/expires_at with status EXPIRED); terminal
// REJECTED/EXPIRED rows reject every update. created_at is kept from
// the first insert.
func (r *PCCRepo) Save(ctx context.Context, app pcc.Application) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, app.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pcc_application
				(tenant_id, id, employer_id, period_year, status,
				 contributions_clear, group_life_valid, penalties_outstanding_kobo,
				 evidence, submitted_by, submitted_at, reviewed_by, reviewed_at,
				 cert_ref, issued_at, expires_at, notes, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				employer_id                = EXCLUDED.employer_id,
				period_year                = EXCLUDED.period_year,
				status                     = EXCLUDED.status,
				contributions_clear        = EXCLUDED.contributions_clear,
				group_life_valid           = EXCLUDED.group_life_valid,
				penalties_outstanding_kobo = EXCLUDED.penalties_outstanding_kobo,
				evidence                   = EXCLUDED.evidence,
				submitted_by               = EXCLUDED.submitted_by,
				submitted_at               = EXCLUDED.submitted_at,
				reviewed_by                = EXCLUDED.reviewed_by,
				reviewed_at                = EXCLUDED.reviewed_at,
				cert_ref                   = EXCLUDED.cert_ref,
				issued_at                  = EXCLUDED.issued_at,
				expires_at                 = EXCLUDED.expires_at,
				notes                      = EXCLUDED.notes,
				updated_at                 = now()
			WHERE pcc_application.status NOT IN ('ISSUED','REJECTED','EXPIRED')
			   OR (pcc_application.status = 'ISSUED'
			       AND EXCLUDED.status = 'EXPIRED'
			       AND EXCLUDED.cert_ref   IS NOT DISTINCT FROM pcc_application.cert_ref
			       AND EXCLUDED.issued_at  IS NOT DISTINCT FROM pcc_application.issued_at
			       AND EXCLUDED.expires_at IS NOT DISTINCT FROM pcc_application.expires_at)`,
			app.TenantID, app.ID, app.EmployerID, app.PeriodYear, string(app.Status),
			app.ContributionsClear, app.GroupLifeValid, int64(app.PenaltiesOutstanding),
			evidenceJSON(app.Evidence), nullString(app.SubmittedBy), nullTimePtr(app.SubmittedAt),
			nullString(app.ReviewedBy), nullTimePtr(app.ReviewedAt),
			nullString(app.CertRef), nullTimePtr(app.IssuedAt), nullTimePtr(app.ExpiresAt),
			app.Notes, app.CreatedAt, app.UpdatedAt)
		return err
	})
}

// Get returns one application (pcc.Repo); found=false when absent.
func (r *PCCRepo) Get(ctx context.Context, tenantID, id string) (pcc.Application, bool, error) {
	if r.nilDB() {
		return pcc.Application{}, false, nil
	}
	var app pcc.Application
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		app, err = scanPCC(tx.QueryRowContext(ctx, `
			SELECT `+pccCols+` FROM pcc_application
			WHERE tenant_id = $1 AND id = $2`, tenantID, id))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return pcc.Application{}, false, nil
	}
	if err != nil {
		return pcc.Application{}, false, err
	}
	return app, true, nil
}

// LoadAll lists a tenant's applications for boot restore, oldest first.
func (r *PCCRepo) LoadAll(ctx context.Context, tenantID string) ([]pcc.Application, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []pcc.Application
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+pccCols+` FROM pcc_application
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			app, err := scanPCC(rows)
			if err != nil {
				return err
			}
			out = append(out, app)
		}
		return rows.Err()
	})
	return out, err
}

package store

// Wave 13 (Track C, NFR-10): Postgres repository for the NDPA 2023 +
// GAID 2025 data-protection register and the PenCom Revised ICT
// Guidelines VAPT evidence pack (internal/dataprotection). The engine
// keeps its fast in-memory maps and writes through to this repo on every
// mutation; on boot / lazy first-touch it rehydrates via LoadAll
// (dataprotection.Engine.Restore, DB-wins per entity). See
// db/migrations/0028_dataprotection.sql.
//
// A nil receiver (or nil DB) is a safe no-op, matching the platform's
// nil-safe repo convention.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/dataprotection"
)

// DPRepo persists the data-protection register in Postgres,
// tenant-scoped via WithTenant. It implements dataprotection.Repo.
type DPRepo struct{ db *DB }

// NewDPRepo returns the Postgres-backed dataprotection.Repo.
func NewDPRepo(db *DB) *DPRepo { return &DPRepo{db: db} }

// Compile-time check: DPRepo satisfies the register contract.
var _ dataprotection.Repo = (*DPRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *DPRepo) nilDB() bool { return r == nil || r.db == nil }

// ---------------------------------------------------------------------------
// dp_dpo — DPO appointment record
// ---------------------------------------------------------------------------

const dpDPOCols = `tenant_id, id, name, email, COALESCE(phone,''),
	appointed_at, active, created_at, updated_at`

func scanDPO(row interface{ Scan(...any) error }) (dataprotection.DPO, error) {
	var d dataprotection.DPO
	err := row.Scan(&d.TenantID, &d.ID, &d.Name, &d.Email, &d.Phone,
		&d.AppointedAt, &d.Active, &d.CreatedAt, &d.UpdatedAt)
	return d, err
}

// SaveDPO upserts one DPO record (dataprotection.Repo), keyed
// (tenant, id): the first insert keeps created_at; supersession flips
// active/updated_at.
func (r *DPRepo) SaveDPO(ctx context.Context, d dataprotection.DPO) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, d.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO dp_dpo
				(tenant_id, id, name, email, phone, appointed_at, active, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				name         = EXCLUDED.name,
				email        = EXCLUDED.email,
				phone        = EXCLUDED.phone,
				appointed_at = EXCLUDED.appointed_at,
				active       = EXCLUDED.active,
				updated_at   = now()`,
			d.TenantID, d.ID, d.Name, d.Email, nullString(d.Phone),
			d.AppointedAt, d.Active, d.CreatedAt)
		return err
	})
}

// ---------------------------------------------------------------------------
// dp_dpia — DPIA register
// ---------------------------------------------------------------------------

const dpDPIACols = `tenant_id, id, title, purpose, risk,
	COALESCE(mitigations,''), status, COALESCE(approved_by,''), approved_at,
	review_due, created_at, updated_at`

func scanDPIA(row interface{ Scan(...any) error }) (dataprotection.DPIA, error) {
	var d dataprotection.DPIA
	var risk, status string
	var approvedAt sql.NullTime
	err := row.Scan(&d.TenantID, &d.ID, &d.Title, &d.Purpose, &risk,
		&d.Mitigations, &status, &d.ApprovedBy, &approvedAt,
		&d.ReviewDue, &d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		return dataprotection.DPIA{}, err
	}
	d.Risk = dataprotection.RiskRating(risk)
	d.Status = dataprotection.DPIAStatus(status)
	if approvedAt.Valid {
		at := approvedAt.Time
		d.ApprovedAt = &at
	}
	return d, nil
}

// SaveDPIA upserts one DPIA register entry (dataprotection.Repo).
func (r *DPRepo) SaveDPIA(ctx context.Context, d dataprotection.DPIA) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, d.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO dp_dpia
				(tenant_id, id, title, purpose, risk, mitigations, status,
				 approved_by, approved_at, review_due, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				title       = EXCLUDED.title,
				purpose     = EXCLUDED.purpose,
				risk        = EXCLUDED.risk,
				mitigations = EXCLUDED.mitigations,
				status      = EXCLUDED.status,
				approved_by = EXCLUDED.approved_by,
				approved_at = EXCLUDED.approved_at,
				review_due  = EXCLUDED.review_due,
				updated_at  = now()`,
			d.TenantID, d.ID, d.Title, d.Purpose, string(d.Risk),
			nullString(d.Mitigations), string(d.Status), nullString(d.ApprovedBy),
			nullTimePtr(d.ApprovedAt), d.ReviewDue, d.CreatedAt)
		return err
	})
}

// ---------------------------------------------------------------------------
// dp_processor — processor agreements register
// ---------------------------------------------------------------------------

const dpProcessorCols = `tenant_id, id, vendor, purpose, signed_on,
	expires_on, created_at, updated_at`

func scanProcessor(row interface{ Scan(...any) error }) (dataprotection.ProcessorAgreement, error) {
	var p dataprotection.ProcessorAgreement
	err := row.Scan(&p.TenantID, &p.ID, &p.Vendor, &p.Purpose, &p.SignedOn,
		&p.ExpiresOn, &p.CreatedAt, &p.UpdatedAt)
	return p, err
}

// SaveProcessor upserts one processor agreement (dataprotection.Repo).
func (r *DPRepo) SaveProcessor(ctx context.Context, p dataprotection.ProcessorAgreement) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, p.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO dp_processor
				(tenant_id, id, vendor, purpose, signed_on, expires_on, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				vendor     = EXCLUDED.vendor,
				purpose    = EXCLUDED.purpose,
				signed_on  = EXCLUDED.signed_on,
				expires_on = EXCLUDED.expires_on,
				updated_at = now()`,
			p.TenantID, p.ID, p.Vendor, p.Purpose, p.SignedOn, p.ExpiresOn, p.CreatedAt)
		return err
	})
}

// ---------------------------------------------------------------------------
// dp_audit_return — annual NDPC compliance audit return
// ---------------------------------------------------------------------------

const dpReturnCols = `tenant_id, id, year, submitted, submitted_at,
	COALESCE(ref,''), created_at, updated_at`

func scanReturn(row interface{ Scan(...any) error }) (dataprotection.AuditReturn, error) {
	var a dataprotection.AuditReturn
	var submittedAt sql.NullTime
	err := row.Scan(&a.TenantID, &a.ID, &a.Year, &a.Submitted, &submittedAt,
		&a.Ref, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return dataprotection.AuditReturn{}, err
	}
	if submittedAt.Valid {
		at := submittedAt.Time
		a.SubmittedAt = &at
	}
	return a, nil
}

// SaveAuditReturn upserts one annual audit return (dataprotection.Repo).
func (r *DPRepo) SaveAuditReturn(ctx context.Context, a dataprotection.AuditReturn) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, a.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO dp_audit_return
				(tenant_id, id, year, submitted, submitted_at, ref, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				submitted    = EXCLUDED.submitted,
				submitted_at = EXCLUDED.submitted_at,
				ref          = EXCLUDED.ref,
				updated_at   = now()`,
			a.TenantID, a.ID, a.Year, a.Submitted, nullTimePtr(a.SubmittedAt),
			nullString(a.Ref), a.CreatedAt)
		return err
	})
}

// ---------------------------------------------------------------------------
// dp_breach — personal-data breach workflow
// ---------------------------------------------------------------------------

const dpBreachCols = `tenant_id, id, detected_at, description,
	affected_count, severity, status, ndpc_notified_at,
	subjects_notified_at, created_at, updated_at`

func scanBreach(row interface{ Scan(...any) error }) (dataprotection.Breach, error) {
	var b dataprotection.Breach
	var severity, status string
	var ndpcAt, subjectsAt sql.NullTime
	err := row.Scan(&b.TenantID, &b.ID, &b.DetectedAt, &b.Description,
		&b.AffectedCount, &severity, &status, &ndpcAt,
		&subjectsAt, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return dataprotection.Breach{}, err
	}
	b.Severity = dataprotection.BreachSeverity(severity)
	b.Status = dataprotection.BreachStatus(status)
	if ndpcAt.Valid {
		at := ndpcAt.Time
		b.NDPCNotifiedAt = &at
	}
	if subjectsAt.Valid {
		at := subjectsAt.Time
		b.SubjectsNotifiedAt = &at
	}
	return b, nil
}

// SaveBreach upserts one breach record (dataprotection.Repo).
func (r *DPRepo) SaveBreach(ctx context.Context, b dataprotection.Breach) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, b.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO dp_breach
				(tenant_id, id, detected_at, description, affected_count,
				 severity, status, ndpc_notified_at, subjects_notified_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				detected_at          = EXCLUDED.detected_at,
				description          = EXCLUDED.description,
				affected_count       = EXCLUDED.affected_count,
				severity             = EXCLUDED.severity,
				status               = EXCLUDED.status,
				ndpc_notified_at     = EXCLUDED.ndpc_notified_at,
				subjects_notified_at = EXCLUDED.subjects_notified_at,
				updated_at           = now()`,
			b.TenantID, b.ID, b.DetectedAt, b.Description, b.AffectedCount,
			string(b.Severity), string(b.Status), nullTimePtr(b.NDPCNotifiedAt),
			nullTimePtr(b.SubjectsNotifiedAt), b.CreatedAt)
		return err
	})
}

// ---------------------------------------------------------------------------
// dp_vapt — VAPT engagements
// ---------------------------------------------------------------------------

const dpVAPTCols = `tenant_id, id, vendor, scope, started_on, completed_on,
	findings_critical, findings_high, findings_medium, findings_low,
	COALESCE(report_ref,''), retest_due, pencom_reported_at, created_at, updated_at`

func scanVAPT(row interface{ Scan(...any) error }) (dataprotection.VAPTEngagement, error) {
	var v dataprotection.VAPTEngagement
	var completed, retestDue, reportedAt sql.NullTime
	err := row.Scan(&v.TenantID, &v.ID, &v.Vendor, &v.Scope, &v.StartedOn, &completed,
		&v.FindingsCritical, &v.FindingsHigh, &v.FindingsMedium, &v.FindingsLow,
		&v.ReportRef, &retestDue, &reportedAt, &v.CreatedAt, &v.UpdatedAt)
	if err != nil {
		return dataprotection.VAPTEngagement{}, err
	}
	if completed.Valid {
		at := completed.Time
		v.CompletedOn = &at
	}
	if retestDue.Valid {
		at := retestDue.Time
		v.RetestDue = &at
	}
	if reportedAt.Valid {
		at := reportedAt.Time
		v.PencomReportedAt = &at
	}
	return v, nil
}

// SaveVAPT upserts one VAPT engagement (dataprotection.Repo).
func (r *DPRepo) SaveVAPT(ctx context.Context, v dataprotection.VAPTEngagement) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, v.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO dp_vapt
				(tenant_id, id, vendor, scope, started_on, completed_on,
				 findings_critical, findings_high, findings_medium, findings_low,
				 report_ref, retest_due, pencom_reported_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				vendor             = EXCLUDED.vendor,
				scope              = EXCLUDED.scope,
				started_on         = EXCLUDED.started_on,
				completed_on       = EXCLUDED.completed_on,
				findings_critical  = EXCLUDED.findings_critical,
				findings_high      = EXCLUDED.findings_high,
				findings_medium    = EXCLUDED.findings_medium,
				findings_low       = EXCLUDED.findings_low,
				report_ref         = EXCLUDED.report_ref,
				retest_due         = EXCLUDED.retest_due,
				pencom_reported_at = EXCLUDED.pencom_reported_at,
				updated_at         = now()`,
			v.TenantID, v.ID, v.Vendor, v.Scope, v.StartedOn, nullTimePtr(v.CompletedOn),
			v.FindingsCritical, v.FindingsHigh, v.FindingsMedium, v.FindingsLow,
			nullString(v.ReportRef), nullTimePtr(v.RetestDue),
			nullTimePtr(v.PencomReportedAt), v.CreatedAt)
		return err
	})
}

// ---------------------------------------------------------------------------
// LoadAll — boot restore
// ---------------------------------------------------------------------------

// LoadAll loads every data-protection entity for one tenant (boot
// restore), in registration order per table.
func (r *DPRepo) LoadAll(ctx context.Context, tenantID string) (dataprotection.LoadResult, error) {
	var res dataprotection.LoadResult
	if r.nilDB() {
		return res, nil
	}
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		queries := []struct {
			sql  string
			scan func(rows *sql.Rows) error
		}{
			{`SELECT ` + dpDPOCols + ` FROM dp_dpo WHERE tenant_id = $1 ORDER BY created_at, id`,
				func(rows *sql.Rows) error {
					d, err := scanDPO(rows)
					if err == nil {
						res.DPOs = append(res.DPOs, d)
					}
					return err
				}},
			{`SELECT ` + dpDPIACols + ` FROM dp_dpia WHERE tenant_id = $1 ORDER BY created_at, id`,
				func(rows *sql.Rows) error {
					d, err := scanDPIA(rows)
					if err == nil {
						res.DPIAs = append(res.DPIAs, d)
					}
					return err
				}},
			{`SELECT ` + dpProcessorCols + ` FROM dp_processor WHERE tenant_id = $1 ORDER BY created_at, id`,
				func(rows *sql.Rows) error {
					p, err := scanProcessor(rows)
					if err == nil {
						res.Processors = append(res.Processors, p)
					}
					return err
				}},
			{`SELECT ` + dpReturnCols + ` FROM dp_audit_return WHERE tenant_id = $1 ORDER BY year`,
				func(rows *sql.Rows) error {
					a, err := scanReturn(rows)
					if err == nil {
						res.AuditReturns = append(res.AuditReturns, a)
					}
					return err
				}},
			{`SELECT ` + dpBreachCols + ` FROM dp_breach WHERE tenant_id = $1 ORDER BY created_at, id`,
				func(rows *sql.Rows) error {
					b, err := scanBreach(rows)
					if err == nil {
						res.Breaches = append(res.Breaches, b)
					}
					return err
				}},
			{`SELECT ` + dpVAPTCols + ` FROM dp_vapt WHERE tenant_id = $1 ORDER BY created_at, id`,
				func(rows *sql.Rows) error {
					v, err := scanVAPT(rows)
					if err == nil {
						res.VAPT = append(res.VAPT, v)
					}
					return err
				}},
		}
		for _, q := range queries {
			rows, err := tx.QueryContext(ctx, q.sql, tenantID)
			if err != nil {
				return err
			}
			for rows.Next() {
				if err := q.scan(rows); err != nil {
					rows.Close()
					return err
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
		return nil
	})
	return res, err
}

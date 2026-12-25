package store

// Wave 12 (Track B, NFR-10): Postgres repository for the PRA 2014 s.4(5)
// group life insurance policy register (internal/grouplife). The engine
// keeps its fast in-memory maps and writes through to this repo on every
// mutation; on boot / lazy first-touch it rehydrates via LoadAll
// (grouplife.Engine.Restore, DB-wins per policy). See
// db/migrations/0025_group_life.sql.
//
// The repo also carries the emolument read for the statutory 3x coverage
// check: AnnualEmolumentKobo derives the employer's annual total emolument
// from the DURABLE payroll data — the contribution lines the contribution
// service persists (contribution_schedule/contribution, 0001) — as 12x
// the latest period's monthly gross payroll. The read is deliberately
// cross-table (read-only) so the employer-portal coverage route never
// depends on another service's in-memory state.
//
// Money is integer kobo (DA-03). A nil receiver (or nil DB) is a safe
// no-op, matching the platform's nil-safe repo convention.

import (
	"context"
	"database/sql"
	"math"

	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/money"
)

// GroupLifeRepo persists group-life policies in Postgres, tenant-scoped
// via WithTenant. It implements grouplife.Repo.
type GroupLifeRepo struct{ db *DB }

// NewGroupLifeRepo returns the Postgres-backed grouplife.Repo.
func NewGroupLifeRepo(db *DB) *GroupLifeRepo { return &GroupLifeRepo{db: db} }

// Compile-time check: GroupLifeRepo satisfies the register contract.
var _ grouplife.Repo = (*GroupLifeRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *GroupLifeRepo) nilDB() bool { return r == nil || r.db == nil }

// groupLifeCols is the canonical column list for group_life_policy scans.
const groupLifeCols = `tenant_id, id, employer_id, insurer_name,
	COALESCE(insurer_licence,''), policy_number, coverage_kobo, premium_kobo,
	employees_covered, starts_on, expires_on, status,
	COALESCE(superseded_by,''), COALESCE(verified_by,''), verified_at,
	COALESCE(evidence_ref,''), created_at, updated_at`

// scanGroupLife scans one group_life_policy row into a grouplife.Policy.
func scanGroupLife(row interface{ Scan(...any) error }) (grouplife.Policy, error) {
	var p grouplife.Policy
	var coverage, premium int64
	var status string
	var verifiedAt sql.NullTime
	err := row.Scan(&p.TenantID, &p.ID, &p.EmployerID, &p.InsurerName,
		&p.InsurerLicence, &p.PolicyNumber, &coverage, &premium,
		&p.EmployeesCovered, &p.StartsOn, &p.ExpiresOn, &status,
		&p.SupersededBy, &p.VerifiedBy, &verifiedAt,
		&p.EvidenceRef, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return grouplife.Policy{}, err
	}
	p.CoverageKobo = money.Kobo(coverage)
	p.PremiumKobo = money.Kobo(premium)
	p.Status = grouplife.Status(status)
	if verifiedAt.Valid {
		at := verifiedAt.Time
		p.VerifiedAt = &at
	}
	return p, nil
}

// Save upserts one group-life policy (grouplife.Repo), keyed (tenant, id):
// the first insert keeps created_at; later saves (supersede / verify /
// expire / cancel transitions) update the mutable state. created_at is
// carried in from the engine so a first write keeps the registration
// timestamp.
func (r *GroupLifeRepo) Save(ctx context.Context, p grouplife.Policy) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, p.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO group_life_policy
				(tenant_id, id, employer_id, insurer_name, insurer_licence,
				 policy_number, coverage_kobo, premium_kobo, employees_covered,
				 starts_on, expires_on, status, superseded_by, verified_by,
				 verified_at, evidence_ref, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				employer_id      = EXCLUDED.employer_id,
				insurer_name     = EXCLUDED.insurer_name,
				insurer_licence  = EXCLUDED.insurer_licence,
				policy_number    = EXCLUDED.policy_number,
				coverage_kobo    = EXCLUDED.coverage_kobo,
				premium_kobo     = EXCLUDED.premium_kobo,
				employees_covered = EXCLUDED.employees_covered,
				starts_on        = EXCLUDED.starts_on,
				expires_on       = EXCLUDED.expires_on,
				status           = EXCLUDED.status,
				superseded_by    = EXCLUDED.superseded_by,
				verified_by      = EXCLUDED.verified_by,
				verified_at      = EXCLUDED.verified_at,
				evidence_ref     = EXCLUDED.evidence_ref,
				updated_at       = now()`,
			p.TenantID, p.ID, p.EmployerID, p.InsurerName, nullString(p.InsurerLicence),
			p.PolicyNumber, int64(p.CoverageKobo), int64(p.PremiumKobo),
			p.EmployeesCovered, p.StartsOn, p.ExpiresOn, string(p.Status),
			nullString(p.SupersededBy), nullString(p.VerifiedBy),
			nullTimePtr(p.VerifiedAt), nullString(p.EvidenceRef), p.CreatedAt)
		return err
	})
}

// LoadAll lists a tenant's policies for boot restore, oldest first.
func (r *GroupLifeRepo) LoadAll(ctx context.Context, tenantID string) ([]grouplife.Policy, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []grouplife.Policy
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+groupLifeCols+` FROM group_life_policy
			WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanGroupLife(rows)
			if err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// AnnualEmolumentKobo derives the employer's annual total emolument for
// the PRA s.4(5) 3x coverage check from the durable payroll data: 12x the
// monthly gross payroll of the employer's LATEST contribution schedule
// period (contribution.gross_kobo is the monthly gross used for the 8/10
// statutory split). hasData=false when the employer has no contribution
// rows at all — the caller then fails closed with a data_gap (an unknown
// emolument is never treated as covered).
//
// The annualisation is integer math, saturating at math.MaxInt64 on
// overflow rather than wrapping (same fail-closed rationale as
// grouplife.mulKobo3). This is an emolument PROXY: total emolument in the
// statute is broader than the pensionable gross, but the payroll schedule
// is the only durable emolument source the platform holds.
func (r *GroupLifeRepo) AnnualEmolumentKobo(ctx context.Context, tenant, employerID string) (money.Kobo, bool, error) {
	if r.nilDB() {
		return 0, false, nil
	}
	var monthly sql.NullInt64
	err := r.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT SUM(c.gross_kobo)
			FROM contribution c
			JOIN contribution_schedule s ON s.id = c.schedule_id AND s.tenant_id = c.tenant_id
			WHERE c.tenant_id = $1 AND s.employer_id = $2
			  AND s.period = (
				SELECT MAX(period) FROM contribution_schedule
				WHERE tenant_id = $1 AND employer_id = $2
			  )`, tenant, employerID).Scan(&monthly)
	})
	if err != nil {
		return 0, false, err
	}
	if !monthly.Valid || monthly.Int64 <= 0 {
		return 0, false, nil
	}
	if monthly.Int64 > math.MaxInt64/12 {
		return money.Kobo(math.MaxInt64), true, nil
	}
	return money.Kobo(monthly.Int64 * 12), true, nil
}

package store

// Wave 6 (NFR-10 durability): Postgres repository for the member registry
// (FR-107 / FR-201 / SCM-03). The registry in internal/member keeps its
// fast in-memory maps and writes through to this repo on every mutation;
// on boot it rehydrates via LoadPersons / LoadRSAs / LoadNominees /
// LoadEmployments (member.Registry.Restore). Rows live in the canonical
// tables from db/migrations/0001_init.sql (person, rsa_account, nominee)
// plus rsa_employment (0020) for the employment history.
//
// Migration 0019 added rsa_account.pin_fail_reason, so the PenCom
// rejection reason is durable alongside the FAILED status. Migration 0020
// added rsa_employment, so employer changes (to_date end-dating) are
// durable too — the table is intentionally not WORM (see 0020 header).

import (
	"context"
	"database/sql"
	"time"

	"github.com/munisp/pfaengine/internal/member"
)

// MemberRepo persists persons, RSAs and nominees in Postgres. All writes
// are tenant-scoped upserts inside WithTenant. A nil receiver (or nil DB)
// is a safe no-op, matching the platform's nil-safe repo convention.
type MemberRepo struct{ db *DB }

// NewMemberRepo returns the Postgres-backed member.Repo.
func NewMemberRepo(db *DB) *MemberRepo { return &MemberRepo{db: db} }

// Compile-time check: MemberRepo satisfies the registry's Repo contract.
var _ member.Repo = (*MemberRepo)(nil)

// SavePerson upserts one person (member.Repo), including the SCM-03
// lifecycle category. created_at is kept from the first insert.
func (r *MemberRepo) SavePerson(ctx context.Context, p member.Person) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, p.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO person (id, tenant_id, full_name, dob, phone, email, category, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (id) DO UPDATE SET
				full_name = EXCLUDED.full_name,
				dob       = EXCLUDED.dob,
				phone     = EXCLUDED.phone,
				email     = EXCLUDED.email,
				category  = EXCLUDED.category`,
			p.ID, p.TenantID, p.FullName, nullableDate(p.DOB),
			nullString(p.Phone), nullString(p.Email), string(p.Category),
			p.CreatedAt)
		return err
	})
}

// SaveRSA upserts one RSA (member.Repo): PIN, PIN status, fund/scheme,
// account status and contribution rate. The PIN is stored NULL until
// PenCom issues it. Nominees are persisted separately (SaveNominee).
// Wave 13 (Track B): the child-RSA linkage (is_child, guardian person,
// relationship, consent reference — db/migrations/0027_child_rsa.sql)
// persists alongside; the guardian linkage is immutable after opening,
// so re-saves only refresh the consent reference and flag defensively.
func (r *MemberRepo) SaveRSA(ctx context.Context, rsa member.RSA) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, rsa.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO rsa_account (id, tenant_id, person_id, pin, pin_status, pin_fail_reason, fund_id, scheme_id, status, contrib_rate_pct, opened_at, is_child, guardian_person_id, guardian_relationship, guardian_consent_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
			ON CONFLICT (id) DO UPDATE SET
				pin              = EXCLUDED.pin,
				pin_status       = EXCLUDED.pin_status,
				pin_fail_reason  = EXCLUDED.pin_fail_reason,
				fund_id          = EXCLUDED.fund_id,
				scheme_id        = EXCLUDED.scheme_id,
				status           = EXCLUDED.status,
				contrib_rate_pct = EXCLUDED.contrib_rate_pct`,
			rsa.ID, rsa.TenantID, rsa.PersonID, nullString(rsa.PIN),
			string(rsa.PINStatus), nullString(rsa.PINFailReason), rsa.FundID,
			nullString(rsa.SchemeID), rsa.Status, rsa.ContribRatePct, rsa.OpenedAt,
			rsa.Child, nullString(rsa.GuardianPersonID),
			nullString(rsa.GuardianRelationship), nullString(rsa.GuardianConsentRef))
		return err
	})
}

// SaveNominee upserts one nominee row (member.Repo). The nominee carries
// its registry-assigned ID (member.AddNominee), so re-saves are
// idempotent. Wave 14 (RSA merge): the conflict update also re-keys
// rsa_id, so re-saving a nominee against a different RSA MOVES the row —
// that is exactly how member.Registry.MergeRSA re-homes the duplicate's
// nominees onto the primary. Same-RSA re-saves are unchanged no-ops.
func (r *MemberRepo) SaveNominee(ctx context.Context, tenantID, rsaID string, n member.Nominee) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO nominee (id, tenant_id, rsa_id, name, relationship, share_percent, evidence_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (id) DO UPDATE SET
				rsa_id        = EXCLUDED.rsa_id,
				name          = EXCLUDED.name,
				relationship  = EXCLUDED.relationship,
				share_percent = EXCLUDED.share_percent,
				evidence_ref  = EXCLUDED.evidence_ref`,
			n.ID, tenantID, rsaID, n.Name, n.Relationship, n.SharePercent, n.EvidenceRef)
		return err
	})
}

// SaveEmployment upserts one employment-history row (member.Repo). The
// record carries its registry-assigned ID (member.AddEmployment), so
// re-saves — e.g. setting to_date when the member changes employer — are
// idempotent upserts. An empty To maps to NULL (current employment).
// Wave 14 (RSA merge): the conflict update also re-keys rsa_id, so
// re-saving a record against a different RSA MOVES the row — that is how
// member.Registry.MergeRSA re-homes the duplicate's employment history.
func (r *MemberRepo) SaveEmployment(ctx context.Context, tenantID, rsaID string, e member.Employment) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO rsa_employment (id, tenant_id, rsa_id, employer_id, from_date, to_date)
			VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (id) DO UPDATE SET
				rsa_id      = EXCLUDED.rsa_id,
				employer_id = EXCLUDED.employer_id,
				from_date   = EXCLUDED.from_date,
				to_date     = EXCLUDED.to_date`,
			e.ID, tenantID, rsaID, e.EmployerID, e.From, nullableDate(e.To))
		return err
	})
}

// LoadPersons lists a tenant's persons for boot rehydration (member.Repo).
func (r *MemberRepo) LoadPersons(ctx context.Context, tenantID string) ([]member.Person, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []member.Person
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, full_name, dob, phone, email, category, created_at
			FROM person WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p member.Person
			var dob time.Time
			var phone, email sql.NullString
			var category string
			if err := rows.Scan(&p.ID, &p.TenantID, &p.FullName, &dob,
				&phone, &email, &category, &p.CreatedAt); err != nil {
				return err
			}
			p.DOB = dob.Format("2006-01-02")
			p.Phone, p.Email = phone.String, email.String
			p.Category = member.Category(category)
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// LoadRSAs lists a tenant's RSAs (without nominees) for boot rehydration
// (member.Repo).
func (r *MemberRepo) LoadRSAs(ctx context.Context, tenantID string) ([]member.RSA, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []member.RSA
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, person_id, pin, pin_status, pin_fail_reason, fund_id, scheme_id, status, contrib_rate_pct, opened_at,
				is_child, guardian_person_id, guardian_relationship, guardian_consent_ref
			FROM rsa_account WHERE tenant_id = $1 ORDER BY opened_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rsa member.RSA
			var pin, failReason, scheme, guardian, relationship, consentRef sql.NullString
			var pinStatus string
			if err := rows.Scan(&rsa.ID, &rsa.TenantID, &rsa.PersonID, &pin,
				&pinStatus, &failReason, &rsa.FundID, &scheme, &rsa.Status,
				&rsa.ContribRatePct, &rsa.OpenedAt, &rsa.Child,
				&guardian, &relationship, &consentRef); err != nil {
				return err
			}
			rsa.PIN, rsa.SchemeID = pin.String, scheme.String
			rsa.PINFailReason = failReason.String
			rsa.PINStatus = member.PINStatus(pinStatus)
			rsa.GuardianPersonID = guardian.String
			rsa.GuardianRelationship = relationship.String
			rsa.GuardianConsentRef = consentRef.String
			out = append(out, rsa)
		}
		return rows.Err()
	})
	return out, err
}

// LoadNominees lists a tenant's nominee rows with their RSA IDs for boot
// rehydration (member.Repo).
func (r *MemberRepo) LoadNominees(ctx context.Context, tenantID string) ([]member.NomineeRecord, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []member.NomineeRecord
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, rsa_id, name, relationship, share_percent, evidence_ref
			FROM nominee WHERE tenant_id = $1 ORDER BY id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec member.NomineeRecord
			if err := rows.Scan(&rec.Nominee.ID, &rec.RSAID, &rec.Nominee.Name,
				&rec.Nominee.Relationship, &rec.Nominee.SharePercent,
				&rec.Nominee.EvidenceRef); err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// LoadEmployments lists a tenant's employment rows with their RSA IDs for
// boot rehydration (member.Repo), ordered chronologically (from_date, id)
// so the rehydrated history preserves the recorded order. A NULL to_date
// maps back to an empty To (current employment).
func (r *MemberRepo) LoadEmployments(ctx context.Context, tenantID string) ([]member.EmploymentRecord, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []member.EmploymentRecord
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, rsa_id, employer_id, from_date, to_date
			FROM rsa_employment WHERE tenant_id = $1 ORDER BY from_date, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec member.EmploymentRecord
			var from time.Time
			var to sql.NullTime
			if err := rows.Scan(&rec.Employment.ID, &rec.RSAID,
				&rec.Employment.EmployerID, &from, &to); err != nil {
				return err
			}
			rec.Employment.From = from.Format("2006-01-02")
			if to.Valid {
				rec.Employment.To = to.Time.Format("2006-01-02")
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// nullableDate maps an empty DOB string to NULL (invalid otherwise); the
// person.dob column is NOT NULL, so an empty DOB fails the insert and is
// reported via persist.OnError — callers always pass a real date.
func nullableDate(s string) any {
	if s == "" {
		return nil
	}
	return s
}

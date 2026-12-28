package store

// Wave 33 Track 5: CreditScoreRepo persists the pension-score credit
// passport state (internal/creditscore, db/migrations/0048_creditscore.sql):
//
//   - credit_consent        — the NDPA consent register. SaveConsent
//     upserts keyed (tenant, id); the DB guard trigger
//     (credit_consent_update_guard) narrows updates to the one-way
//     GRANTED -> REVOKED (+revoked_at) transition, so an UPDATE here can
//     only ever be a revocation. LoadConsents feeds engine boot restore.
//   - credit_score_snapshot — WORM score snapshots (first-write-wins on
//     id via ON CONFLICT DO NOTHING; the WORM trigger rejects edits).
//     LatestSnapshot backs the 24h freshness window.
//   - credit_score_pull     — WORM partner-pull audit lines.
//
// Every method is safe on a nil receiver or nil *DB (mirroring
// ledger_repo.go / snapshot_repo.go): writes are no-ops returning nil,
// reads return empty results — the engine then runs in-memory.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/munisp/pfaengine/internal/creditscore"
)

// CreditScoreRepo implements creditscore.Repo against Postgres.
type CreditScoreRepo struct{ db *DB }

// NewCreditScoreRepo returns the Postgres-backed credit-score repository.
func NewCreditScoreRepo(db *DB) *CreditScoreRepo { return &CreditScoreRepo{db: db} }

var _ creditscore.Repo = (*CreditScoreRepo)(nil)

// SaveConsent upserts one consent keyed (tenant, id). On conflict only
// status/revoked_at are written — matching the DB guard trigger; any
// attempt to rewrite identity/scope/timestamps is rejected at the DB
// layer (fail-closed tamper evidence).
func (r *CreditScoreRepo) SaveConsent(ctx context.Context, c creditscore.Consent) error {
	if r == nil || r.db == nil {
		return nil
	}
	var revokedAt any
	if c.RevokedAt != nil {
		revokedAt = *c.RevokedAt
	}
	return r.db.WithTenant(ctx, c.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO credit_consent
			 (tenant_id, id, rsa_id, partner, scope, status, granted_at, expires_at, revoked_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			 ON CONFLICT (tenant_id, id) DO UPDATE
			 SET status = EXCLUDED.status, revoked_at = EXCLUDED.revoked_at`,
			c.TenantID, c.ID, c.RSAID, c.Partner, string(c.Scope), string(c.Status),
			c.GrantedAt, c.ExpiresAt, revokedAt)
		return err
	})
}

// LoadConsents lists a tenant's consents (oldest first) for boot restore.
func (r *CreditScoreRepo) LoadConsents(ctx context.Context, tenantID string) ([]creditscore.Consent, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []creditscore.Consent
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, rsa_id, partner, scope, status, granted_at, expires_at, revoked_at
			 FROM credit_consent WHERE tenant_id = $1
			 ORDER BY granted_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c creditscore.Consent
			var scope, status string
			var revokedAt sql.NullTime
			if err := rows.Scan(&c.ID, &c.RSAID, &c.Partner, &scope, &status,
				&c.GrantedAt, &c.ExpiresAt, &revokedAt); err != nil {
				return err
			}
			c.TenantID = tenantID
			c.Scope = creditscore.Scope(scope)
			c.Status = creditscore.ConsentStatus(status)
			if revokedAt.Valid {
				t := revokedAt.Time
				c.RevokedAt = &t
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// SaveSnapshot appends one WORM snapshot (first-write-wins on id: a
// retry after a crash never double-writes; a recompute has a fresh id).
func (r *CreditScoreRepo) SaveSnapshot(ctx context.Context, s creditscore.Snapshot) error {
	if r == nil || r.db == nil {
		return nil
	}
	features, err := json.Marshal(s.Features)
	if err != nil {
		return err
	}
	return r.db.WithTenant(ctx, s.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO credit_score_snapshot
			 (tenant_id, id, rsa_id, score, band, features, inputs_hash, computed_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			 ON CONFLICT (tenant_id, id) DO NOTHING`,
			s.TenantID, s.ID, s.RSAID, s.Score, s.Band, features, s.InputsHash, s.ComputedAt)
		return err
	})
}

// LatestSnapshot returns the newest snapshot for (tenant, rsa), or
// ok=false when none exists.
func (r *CreditScoreRepo) LatestSnapshot(ctx context.Context, tenantID, rsaID string) (creditscore.Snapshot, bool, error) {
	if r == nil || r.db == nil {
		return creditscore.Snapshot{}, false, nil
	}
	var s creditscore.Snapshot
	var features []byte
	found := false
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`SELECT id, score, band, features, inputs_hash, computed_at
			 FROM credit_score_snapshot
			 WHERE tenant_id = $1 AND rsa_id = $2
			 ORDER BY computed_at DESC, id DESC LIMIT 1`, tenantID, rsaID)
		err := row.Scan(&s.ID, &s.Score, &s.Band, &features, &s.InputsHash, &s.ComputedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return creditscore.Snapshot{}, false, err
	}
	if err := json.Unmarshal(features, &s.Features); err != nil {
		return creditscore.Snapshot{}, false, err
	}
	s.TenantID, s.RSAID = tenantID, rsaID
	return s, true, nil
}

// RecordPull appends one WORM partner-pull audit line.
func (r *CreditScoreRepo) RecordPull(ctx context.Context, p creditscore.Pull) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithTenant(ctx, p.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO credit_score_pull
			 (tenant_id, id, rsa_id, partner, scope, consent_id, pulled_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7)
			 ON CONFLICT (tenant_id, id) DO NOTHING`,
			p.TenantID, p.ID, p.RSAID, p.Partner, string(p.Scope), p.ConsentID, p.PulledAt)
		return err
	})
}

// LoadPulls lists a tenant's partner-pull audit lines (oldest first) —
// the NDPA accountability report source.
func (r *CreditScoreRepo) LoadPulls(ctx context.Context, tenantID string) ([]creditscore.Pull, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out []creditscore.Pull
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, rsa_id, partner, scope, consent_id, pulled_at
			 FROM credit_score_pull WHERE tenant_id = $1
			 ORDER BY pulled_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p creditscore.Pull
			var scope string
			if err := rows.Scan(&p.ID, &p.RSAID, &p.Partner, &scope, &p.ConsentID, &p.PulledAt); err != nil {
				return err
			}
			p.TenantID = tenantID
			p.Scope = creditscore.Scope(scope)
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

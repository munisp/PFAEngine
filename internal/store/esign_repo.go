package store

// Wave 13 (Track A, NFR-10): Postgres repository for the digital agreement
// execution engine (internal/esign). The engine keeps its fast in-memory
// projection and writes through to this repo on every mutation; on boot /
// lazy first-touch it rehydrates per tenant via LoadSessions + LoadFreezes
// (esign.Engine.Restore, DB-wins per tenant). See db/migrations/
// 0026_esign.sql.
//
// FREEZE CHAIN-FORK ANALYSIS (why the advisory lock — mirrors
// audit_repo.go):
//
//	document_freeze.prev_hash must equal the derived hash of the tenant's
//	current chain tip. A naive "SELECT tip; compute; INSERT" races when
//	two executions land in the SAME tenant concurrently (two members
//	signing different agreements at the same instant): both read tip T,
//	both insert rows with prev_hash=T — the chain forks and Verify flags
//	tampering that never happened.
//
// Instead Freeze opens a tenant-scoped transaction (WithTenant) and takes
// a transaction-scoped advisory lock (pg_advisory_xact_lock) BEFORE
// reading the tip; executions in one tenant serialize across all
// connections, different tenants never block each other, and the lock is
// released on commit/rollback (xact variant — no leak on error paths).
// seq is a global BIGSERIAL allocated explicitly via nextval inside the
// locked section so the derived hash covers the exact value stored;
// chain ORDER per tenant is seq order and gaps from rolled-back
// transactions are harmless (verification checks linkage, not
// contiguity).
//
// A (tenant, document_id) unique-violation maps to
// esign.ErrDocumentFrozen — a domain conflict (the document is already
// executed), NOT an infrastructure failure, so the caller fails closed
// instead of degrading.
//
// Immutability: there is deliberately no UPDATE/DELETE path to
// document_freeze here (engine-enforced WORM, the house style — the
// migration documents why no triggers). esign_session rows only move
// through the lifecycle transitions (PENDING -> SIGNED/EXPIRED/
// CANCELLED); terminal states are guarded in the upsert below and never
// reopen.
//
// A nil receiver (or nil DB) is a safe no-op, matching the platform's
// nil-safe repo convention.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/munisp/pfaengine/internal/esign"
)

// ESignRepo persists esign sessions and freeze rows in Postgres,
// tenant-scoped via WithTenant. It implements esign.Repo.
type ESignRepo struct{ db *DB }

// NewESignRepo returns the Postgres-backed esign.Repo.
func NewESignRepo(db *DB) *ESignRepo { return &ESignRepo{db: db} }

// Compile-time contract check.
var _ esign.Repo = (*ESignRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *ESignRepo) nilDB() bool { return r == nil || r.db == nil }

// esignSessionCols is the canonical column list for esign_session scans.
const esignSessionCols = `tenant_id, id, subject_type, subject_id,
	document_id, agreement_hash, status, COALESCE(status_reason,''),
	COALESCE(otp_ref,''), COALESCE(otp_code_hash,''), otp_expires_at,
	COALESCE(signed_by,''), signed_at, COALESCE(signer_ip,''),
	COALESCE(signer_device_id,''), COALESCE(signer_user_agent,''),
	require_liveness, created_at, updated_at`

// scanESignSession scans one esign_session row into an esign.Session.
func scanESignSession(row interface{ Scan(...any) error }) (esign.Session, error) {
	var s esign.Session
	var status, subjectType string
	var otpExpiresAt, signedAt sql.NullTime
	err := row.Scan(&s.TenantID, &s.ID, &subjectType, &s.SubjectID,
		&s.DocumentID, &s.AgreementHash, &status, &s.StatusReason,
		&s.OTPRef, &s.OTPCodeHash, &otpExpiresAt,
		&s.SignedBy, &signedAt, &s.SignerIP,
		&s.SignerDeviceID, &s.SignerUserAgent,
		&s.RequireLiveness, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return esign.Session{}, err
	}
	s.Status = esign.Status(status)
	s.SubjectType = esign.SubjectType(subjectType)
	s.OTPExpiresAt = timePtr(otpExpiresAt)
	s.SignedAt = timePtr(signedAt)
	return s, nil
}

// SaveSession upserts one session (esign.Repo), keyed (tenant, id). The
// conflict update is guarded on the stored row's status: a row already in
// a terminal state (SIGNED/EXPIRED/CANCELLED) rejects every rewrite — the
// engine lifecycle at the DB level, mirroring the pcc repo's guard. A
// PENDING row accepts any update (OTP issuance, then the terminal
// transition). created_at is kept from the first insert.
func (r *ESignRepo) SaveSession(ctx context.Context, s esign.Session) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, s.TenantID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO esign_session
				(tenant_id, id, subject_type, subject_id, document_id,
				 agreement_hash, status, status_reason, otp_ref, otp_code_hash,
					 otp_expires_at, signed_by, signed_at, signer_ip,
				 signer_device_id, signer_user_agent, require_liveness,
				 created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				subject_type      = EXCLUDED.subject_type,
				subject_id        = EXCLUDED.subject_id,
				document_id       = EXCLUDED.document_id,
				agreement_hash    = EXCLUDED.agreement_hash,
				status            = EXCLUDED.status,
				status_reason     = EXCLUDED.status_reason,
				otp_ref           = EXCLUDED.otp_ref,
				otp_code_hash     = EXCLUDED.otp_code_hash,
				otp_expires_at    = EXCLUDED.otp_expires_at,
				signed_by         = EXCLUDED.signed_by,
				signed_at         = EXCLUDED.signed_at,
				signer_ip         = EXCLUDED.signer_ip,
				signer_device_id  = EXCLUDED.signer_device_id,
				signer_user_agent = EXCLUDED.signer_user_agent,
				require_liveness  = EXCLUDED.require_liveness,
				updated_at        = EXCLUDED.updated_at
			WHERE esign_session.status = 'PENDING'`,
			s.TenantID, s.ID, string(s.SubjectType), s.SubjectID, s.DocumentID,
			s.AgreementHash, string(s.Status), esignNullString(s.StatusReason),
			esignNullString(s.OTPRef), esignNullString(s.OTPCodeHash),
			esignNullTime(s.OTPExpiresAt), esignNullString(s.SignedBy), esignNullTime(s.SignedAt),
			esignNullString(s.SignerIP), esignNullString(s.SignerDeviceID),
			esignNullString(s.SignerUserAgent), s.RequireLiveness, s.CreatedAt, s.UpdatedAt)
		if err != nil {
			return fmt.Errorf("esign: session upsert %s: %w", s.ID, err)
		}
		// A terminal stored row rejects the rewrite (0 rows): mirror the
		// engine's terminal-state guard at the DB level. This is not an
		// error for idempotent replays of the same terminal state (boot
		// Restore re-saves), so report but do not fail — the durable row
		// already holds the terminal truth.
		if n, _ := res.RowsAffected(); n == 0 {
			var stored string
			switch err := tx.QueryRowContext(ctx,
				`SELECT status FROM esign_session WHERE tenant_id=$1 AND id=$2`,
				s.TenantID, s.ID).Scan(&stored); {
			case err == nil && stored != string(s.Status):
				return fmt.Errorf("esign: session %s is terminal (%s) and cannot transition to %s", s.ID, stored, s.Status)
			}
		}
		return nil
	})
}

// LoadSessions returns the tenant's durable sessions in id order
// (esign.Engine.Restore).
func (r *ESignRepo) LoadSessions(ctx context.Context, tenantID string) ([]esign.Session, error) {
	if r.nilDB() {
		return nil, nil
	}
	rows, err := r.db.sql.QueryContext(ctx,
		`SELECT `+esignSessionCols+` FROM esign_session WHERE tenant_id=$1 ORDER BY id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []esign.Session
	for rows.Next() {
		s, err := scanESignSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Freeze atomically extends the tenant freeze chain in the durable store
// and returns the authoritative row (durable seq, prev_hash). See the
// package header for the serialization design. A (tenant, document_id)
// conflict maps to esign.ErrDocumentFrozen (fail-closed domain conflict).
func (r *ESignRepo) Freeze(ctx context.Context, f esign.Freeze) (esign.Freeze, error) {
	if r.nilDB() {
		return f, nil
	}
	err := r.db.WithTenant(ctx, f.TenantID, func(tx *sql.Tx) error {
		// Serialize all freeze appends to this tenant chain for the tx
		// lifetime (same fork analysis as audit_repo.go).
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 307))`,
			"esign_freeze:"+f.TenantID); err != nil {
			return fmt.Errorf("esign: freeze chain lock: %w", err)
		}
		var tipHash string
		var tip esign.Freeze // scan target only — the input row is untouched
		switch err := tx.QueryRowContext(ctx,
			`SELECT seq, tenant_id, document_id, frozen_hash, freeze_reason,
			        COALESCE(esign_session_id,''), frozen_by, frozen_at, prev_hash
			 FROM document_freeze WHERE tenant_id=$1 ORDER BY seq DESC LIMIT 1`,
			f.TenantID).Scan(&tip.Seq, &tip.TenantID, &tip.DocumentID, &tip.FrozenHash,
			&tip.FreezeReason, &tip.ESignSessionID, &tip.FrozenBy,
			&tip.FrozenAt, &tip.PrevHash); {
		case err == sql.ErrNoRows: // empty chain: root link is ""
		case err != nil:
			return fmt.Errorf("esign: freeze tip read: %w", err)
		default:
			tipHash = esign.FreezeHash(tip.PrevHash, &tip)
		}
		// Allocate the global seq explicitly so the derived hash covers the
		// exact value stored (Seq is part of the freeze hash input).
		if err := tx.QueryRowContext(ctx,
			`SELECT nextval(pg_get_serial_sequence('document_freeze','seq'))`).Scan(&f.Seq); err != nil {
			return fmt.Errorf("esign: freeze seq alloc: %w", err)
		}
		f.PrevHash = tipHash
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO document_freeze
			   (seq, tenant_id, document_id, frozen_hash, freeze_reason,
			    esign_session_id, frozen_by, frozen_at, prev_hash)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			f.Seq, f.TenantID, f.DocumentID, f.FrozenHash, f.FreezeReason,
			esignNullString(f.ESignSessionID), f.FrozenBy, f.FrozenAt, f.PrevHash); err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				return fmt.Errorf("%w: %s", esign.ErrDocumentFrozen, f.DocumentID)
			}
			return fmt.Errorf("esign: freeze insert: %w", err)
		}
		return nil
	})
	return f, err
}

// LoadFreezes returns the tenant's durable freeze rows ordered by seq
// (esign.Engine.Restore / chain verification).
func (r *ESignRepo) LoadFreezes(ctx context.Context, tenantID string) ([]esign.Freeze, error) {
	if r.nilDB() {
		return nil, nil
	}
	rows, err := r.db.sql.QueryContext(ctx,
		`SELECT seq, tenant_id, document_id, frozen_hash, freeze_reason,
		        COALESCE(esign_session_id,''), frozen_by, frozen_at, prev_hash
		 FROM document_freeze WHERE tenant_id=$1 ORDER BY seq`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []esign.Freeze
	for rows.Next() {
		var f esign.Freeze
		if err := rows.Scan(&f.Seq, &f.TenantID, &f.DocumentID, &f.FrozenHash,
			&f.FreezeReason, &f.ESignSessionID, &f.FrozenBy, &f.FrozenAt, &f.PrevHash); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// esignNullString maps "" to NULL for the optional columns.
func esignNullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// esignNullTime maps a nil *time.Time to NULL.
func esignNullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

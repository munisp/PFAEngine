package store

// AuditRepo — Postgres write-through repository for the SC-02 WORM audit
// chain (internal/audit). Table: audit_event (db/migrations/0001_init.sql,
// WORM triggers in 0013_worm_ledger.sql). It implements audit.Repo.
//
// CHAIN-FORK ANALYSIS (why the advisory lock):
//
//	prev_hash must equal the hash of the tenant's current chain tip. A
//	naive "SELECT tip; compute; INSERT" races when two services (or two
//	instances of one service) append to the SAME tenant chain
//	concurrently: both read tip T, both insert rows with prev_hash=T —
//	the chain forks and nightly verification flags tampering that never
//	happened. SELECT ... FOR UPDATE on the tip row cannot fix the FIRST
//	append (an empty chain has no row to lock), and SERIALIZABLE would
//	work but forces retry loops on the hot path for zero gain here.
//
// Instead every Append opens a tenant-scoped transaction (WithTenant) and
// takes a transaction-scoped advisory lock keyed by the tenant id
// (pg_advisory_xact_lock) BEFORE reading the tip. Appends to one tenant
// chain serialize across all connections and services; different tenants
// never block each other. The lock is released automatically on
// commit/rollback (xact variant — no leak on error paths).
//
// seq is a global BIGSERIAL shared by all tenants; the row's seq is
// allocated explicitly via nextval inside the locked section so the hash
// can cover the exact value that is stored (the audit hash input includes
// Seq). Chain ORDER per tenant is seq order; gaps from rolled-back
// transactions are harmless (VerifyAt/VerifyDB verify linkage, not
// contiguity).
//
// Hash fidelity across the JSONB round trip is handled in the audit
// package (audit.ComputeHash canonicalizes the after payload; Append
// truncates timestamps to timestamptz microsecond precision), so a row
// loaded back from the DB re-verifies byte-for-byte.

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/munisp/pfaengine/internal/audit"
)

// AuditRepo persists audit events to the WORM audit_event table,
// tenant-scoped via WithTenant. It implements audit.Repo.
type AuditRepo struct{ db *DB }

// NewAuditRepo returns the Postgres-backed audit-chain repository.
func NewAuditRepo(db *DB) *AuditRepo { return &AuditRepo{db: db} }

// Compile-time contract check.
var _ audit.Repo = (*AuditRepo)(nil)

// Append atomically extends the tenant chain in the durable store and
// returns the authoritative event (durable seq, prev_hash, hash). See the
// package header for the serialization design.
func (r *AuditRepo) Append(ctx context.Context, e audit.Event) (audit.Event, error) {
	err := r.db.WithTenant(ctx, e.TenantID, func(tx *sql.Tx) error {
		// Serialize all appends to this tenant chain for the tx lifetime.
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 306))`,
			"audit_chain:"+e.TenantID); err != nil {
			return fmt.Errorf("audit: chain lock: %w", err)
		}
		var tipHash string
		switch err := tx.QueryRowContext(ctx,
			`SELECT hash FROM audit_event WHERE tenant_id=$1 ORDER BY seq DESC LIMIT 1`,
			e.TenantID).Scan(&tipHash); {
		case err == sql.ErrNoRows: // empty chain: root link is ""
		case err != nil:
			return fmt.Errorf("audit: tip read: %w", err)
		}
		// Allocate the global seq explicitly so the hash covers the exact
		// value stored (Seq is part of the audit hash input).
		if err := tx.QueryRowContext(ctx,
			`SELECT nextval(pg_get_serial_sequence('audit_event','seq'))`).Scan(&e.Seq); err != nil {
			return fmt.Errorf("audit: seq alloc: %w", err)
		}
		e.PrevHash = tipHash
		e.Hash = audit.ComputeHash(tipHash, &e)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO audit_event
			   (seq, tenant_id, actor, action, entity_type, entity_id,
			    before, after, consent_ref, kyc_ref, at, prev_hash, hash)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
			e.Seq, e.TenantID, e.Actor, e.Action, e.EntityType, e.EntityID,
			nullBytes(e.Before), nullBytes(e.After),
			auditNullString(e.ConsentRef), auditNullString(e.KYCRef),
			e.At, e.PrevHash, e.Hash); err != nil {
			return fmt.Errorf("audit: insert: %w", err)
		}
		return nil
	})
	return e, err
}

// LoadChain returns the whole tenant chain ordered by seq (durable,
// authoritative). The rows re-verify with audit.ComputeHash.
func (r *AuditRepo) LoadChain(ctx context.Context, tenantID string) ([]audit.Event, error) {
	return r.load(ctx, tenantID, 0)
}

// LoadEventsAfter returns the tenant's durable events with seq > afterSeq
// (read-through projection refresh). Per-tenant seq is monotonic with
// commit order because Append serializes on the tenant advisory lock.
func (r *AuditRepo) LoadEventsAfter(ctx context.Context, tenantID string, afterSeq uint64) ([]audit.Event, error) {
	return r.load(ctx, tenantID, afterSeq)
}

func (r *AuditRepo) load(ctx context.Context, tenantID string, afterSeq uint64) ([]audit.Event, error) {
	rows, err := r.db.sql.QueryContext(ctx,
		`SELECT seq, tenant_id, actor, action, entity_type, entity_id,
		        before, after, COALESCE(consent_ref,''), COALESCE(kyc_ref,''),
		        at, prev_hash, hash
		 FROM audit_event WHERE tenant_id=$1 AND seq>$2 ORDER BY seq`, tenantID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []audit.Event
	for rows.Next() {
		var e audit.Event
		var before, after []byte
		if err := rows.Scan(&e.Seq, &e.TenantID, &e.Actor, &e.Action,
			&e.EntityType, &e.EntityID, &before, &after,
			&e.ConsentRef, &e.KYCRef, &e.At, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		e.Before = before
		e.After = after
		out = append(out, e)
	}
	return out, rows.Err()
}

// Tenants lists every tenant with at least one durable audit event.
func (r *AuditRepo) Tenants(ctx context.Context) ([]string, error) {
	rows, err := r.db.sql.QueryContext(ctx,
		`SELECT DISTINCT tenant_id FROM audit_event ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// nullBytes maps empty JSON payloads to NULL (audit_event.before/after are
// nullable jsonb; "" is not valid JSONB input).
func nullBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// auditNullString maps "" to NULL for the optional reference columns.
func auditNullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

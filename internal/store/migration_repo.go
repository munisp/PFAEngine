package store

// Wave 13 (Track E, NFR-10): Postgres repository for the M&A
// book-migration suite (internal/migration). The engine keeps its fast
// in-memory projection and writes through to this repo on every
// mutation; on boot / lazy first-touch it rehydrates per tenant via
// LoadAll (migration.Engine.Restore, DB-wins per entity). See
// db/migrations/0030_migration.sql.
//
// A nil receiver (or nil DB) is a safe no-op, matching the platform's
// nil-safe repo convention.

import (
	"context"
	"database/sql"

	"github.com/munisp/pfaengine/internal/migration"
)

// MigrationRepo persists migration batches, mapping rows and RSA merge
// decisions in Postgres, tenant-scoped via WithTenant. It implements
// migration.Repo.
type MigrationRepo struct{ db *DB }

// NewMigrationRepo returns the Postgres-backed migration.Repo.
func NewMigrationRepo(db *DB) *MigrationRepo { return &MigrationRepo{db: db} }

// Compile-time contract check.
var _ migration.Repo = (*MigrationRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *MigrationRepo) nilDB() bool { return r == nil || r.db == nil }

// migrationBatchCols is the canonical column list for migration_batch
// scans.
const migrationBatchCols = `tenant_id, id, source_system, label, status,
	rows_total, rows_applied, created_by, created_at,
	COALESCE(applied_by,''), applied_at, notes`

func scanMigrationBatch(row interface{ Scan(...any) error }) (migration.Batch, error) {
	var b migration.Batch
	var status string
	var appliedAt sql.NullTime
	err := row.Scan(&b.TenantID, &b.ID, &b.SourceSystem, &b.Label, &status,
		&b.RowsTotal, &b.RowsApplied, &b.CreatedBy, &b.CreatedAt,
		&b.AppliedBy, &appliedAt, &b.Notes)
	if err != nil {
		return migration.Batch{}, err
	}
	b.Status = migration.BatchStatus(status)
	b.AppliedAt = timePtr(appliedAt)
	return b, nil
}

// SaveBatch upserts one batch (migration.Repo), keyed (tenant, id).
func (r *MigrationRepo) SaveBatch(ctx context.Context, b migration.Batch) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, b.TenantID, func(tx *sql.Tx) error {
		var appliedAt any
		if b.AppliedAt != nil {
			appliedAt = *b.AppliedAt
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO migration_batch
				(tenant_id, id, source_system, label, status, rows_total,
				 rows_applied, created_by, created_at, applied_by, applied_at, notes)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				source_system = EXCLUDED.source_system,
				label         = EXCLUDED.label,
				status        = EXCLUDED.status,
				rows_total    = EXCLUDED.rows_total,
				rows_applied  = EXCLUDED.rows_applied,
				applied_by    = EXCLUDED.applied_by,
				applied_at    = EXCLUDED.applied_at,
				notes         = EXCLUDED.notes`,
			b.TenantID, b.ID, b.SourceSystem, b.Label, string(b.Status),
			b.RowsTotal, b.RowsApplied, b.CreatedBy, b.CreatedAt,
			nullString(b.AppliedBy), appliedAt, b.Notes)
		return err
	})
}

// migrationRowCols is the canonical column list for migration_map scans.
const migrationRowCols = `tenant_id, batch_id, source_ref, member_id,
	COALESCE(rsa_pin,''), row_status, error, applied_at`

func scanMigrationRow(row interface{ Scan(...any) error }) (migration.MapRow, error) {
	var m migration.MapRow
	var status string
	var appliedAt sql.NullTime
	err := row.Scan(&m.TenantID, &m.BatchID, &m.SourceRef, &m.MemberID,
		&m.RSAPIN, &status, &m.Error, &appliedAt)
	if err != nil {
		return migration.MapRow{}, err
	}
	m.Status = migration.RowStatus(status)
	m.AppliedAt = timePtr(appliedAt)
	return m, nil
}

// SaveRow upserts one mapping row (migration.Repo), keyed (tenant,
// batch, source_ref) — a replayed row is an idempotent overwrite,
// never a duplicate.
func (r *MigrationRepo) SaveRow(ctx context.Context, m migration.MapRow) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, m.TenantID, func(tx *sql.Tx) error {
		var appliedAt any
		if m.AppliedAt != nil {
			appliedAt = *m.AppliedAt
		}
		var rsaPIN any
		if m.RSAPIN != "" {
			rsaPIN = m.RSAPIN
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO migration_map
				(tenant_id, batch_id, source_ref, member_id, rsa_pin,
				 row_status, error, applied_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, batch_id, source_ref) DO UPDATE SET
				member_id  = EXCLUDED.member_id,
				rsa_pin    = EXCLUDED.rsa_pin,
				row_status = EXCLUDED.row_status,
				error      = EXCLUDED.error,
				applied_at = EXCLUDED.applied_at`,
			m.TenantID, m.BatchID, m.SourceRef, m.MemberID, rsaPIN,
			string(m.Status), m.Error, appliedAt)
		return err
	})
}

// rsaMergeCols is the canonical column list for rsa_merge scans.
const rsaMergeCols = `tenant_id, id, primary_rsa, duplicate_rsa, status,
	proposed_by, proposed_at, COALESCE(approved_by,''), approved_at,
	executed_at, COALESCE(ledger_ref,'')`

func scanRSAMerge(row interface{ Scan(...any) error }) (migration.Merge, error) {
	var m migration.Merge
	var status string
	var approvedAt, executedAt sql.NullTime
	err := row.Scan(&m.TenantID, &m.ID, &m.PrimaryRSA, &m.DuplicateRSA,
		&status, &m.ProposedBy, &m.ProposedAt, &m.ApprovedBy, &approvedAt,
		&executedAt, &m.LedgerRef)
	if err != nil {
		return migration.Merge{}, err
	}
	m.Status = migration.MergeStatus(status)
	m.ApprovedAt = timePtr(approvedAt)
	m.ExecutedAt = timePtr(executedAt)
	return m, nil
}

// SaveMerge upserts one merge decision (migration.Repo), keyed
// (tenant, id). The rsa_merge_active_duplicate partial unique index
// rejects a second ACTIVE merge for the same duplicate RSA at the DB
// level (defence in depth behind the engine check).
func (r *MigrationRepo) SaveMerge(ctx context.Context, m migration.Merge) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, m.TenantID, func(tx *sql.Tx) error {
		var approvedAt, executedAt, ledgerRef any
		if m.ApprovedAt != nil {
			approvedAt = *m.ApprovedAt
		}
		if m.ExecutedAt != nil {
			executedAt = *m.ExecutedAt
		}
		if m.LedgerRef != "" {
			ledgerRef = m.LedgerRef
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO rsa_merge
				(tenant_id, id, primary_rsa, duplicate_rsa, status,
				 proposed_by, proposed_at, approved_by, approved_at,
				 executed_at, ledger_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				status      = EXCLUDED.status,
				approved_by = EXCLUDED.approved_by,
				approved_at = EXCLUDED.approved_at,
				executed_at = EXCLUDED.executed_at,
				ledger_ref  = EXCLUDED.ledger_ref`,
			m.TenantID, m.ID, m.PrimaryRSA, m.DuplicateRSA, string(m.Status),
			m.ProposedBy, m.ProposedAt, nullString(m.ApprovedBy), approvedAt,
			executedAt, ledgerRef)
		return err
	})
}

// LoadAll returns everything migration.Engine.Restore needs for one
// tenant: batches, their mapping rows, and merge decisions. A nil repo
// returns empty loads.
func (r *MigrationRepo) LoadAll(ctx context.Context, tenant string) ([]migration.Batch, []migration.MapRow, []migration.Merge, error) {
	if r.nilDB() {
		return nil, nil, nil, nil
	}
	var batches []migration.Batch
	var rows []migration.MapRow
	var merges []migration.Merge
	err := r.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		br, err := tx.QueryContext(ctx,
			`SELECT `+migrationBatchCols+` FROM migration_batch WHERE tenant_id = $1 ORDER BY id`, tenant)
		if err != nil {
			return err
		}
		defer br.Close()
		for br.Next() {
			b, err := scanMigrationBatch(br)
			if err != nil {
				return err
			}
			batches = append(batches, b)
		}
		if err := br.Err(); err != nil {
			return err
		}

		mr, err := tx.QueryContext(ctx,
			`SELECT `+migrationRowCols+` FROM migration_map WHERE tenant_id = $1 ORDER BY batch_id, source_ref`, tenant)
		if err != nil {
			return err
		}
		defer mr.Close()
		for mr.Next() {
			m, err := scanMigrationRow(mr)
			if err != nil {
				return err
			}
			rows = append(rows, m)
		}
		if err := mr.Err(); err != nil {
			return err
		}

		gr, err := tx.QueryContext(ctx,
			`SELECT `+rsaMergeCols+` FROM rsa_merge WHERE tenant_id = $1 ORDER BY id`, tenant)
		if err != nil {
			return err
		}
		defer gr.Close()
		for gr.Next() {
			m, err := scanRSAMerge(gr)
			if err != nil {
				return err
			}
			merges = append(merges, m)
		}
		return gr.Err()
	})
	return batches, rows, merges, err
}

// Dual-control actor columns reuse the package's nullString helper
// (onboarding_repo.go): empty string maps to SQL NULL until stamped.
// timePtr (pcc_repo.go) converts nullable timestamps on scans.

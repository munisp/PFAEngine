package store

// Holding snapshot repository (db/migrations/0043, docs/ANALYTICS.md gap
// #5): appends as-of-date copies of unit positions to the WORM
// unit_holding_snapshot table. The writer is invoked from the
// fund-pricing NAV path (internal/funds PublishNAV -> SnapshotHoldings),
// so every NAV publication leaves a source='nav' holdings snapshot for
// the analytics AUM models.
//
// The table is append-only (WORM trigger + REVOKE in 0043): inserts use
// ON CONFLICT DO NOTHING so a same-day re-publication keeps the FIRST
// snapshot and never fails; corrections are new as-of dates, never
// edits.

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/funds"
)

// HoldingSnapshotRepo implements funds.HoldingSnapshotSink against
// Postgres. A nil receiver (or nil db) is a safe no-op, mirroring
// SnapshotRepo.
type HoldingSnapshotRepo struct {
	db *DB
}

// NewHoldingSnapshotRepo returns the Postgres-backed snapshot sink.
func NewHoldingSnapshotRepo(db *DB) *HoldingSnapshotRepo {
	return &HoldingSnapshotRepo{db: db}
}

// SnapshotHoldings appends `rows` as source='nav' snapshots at asOfDate
// (YYYY-MM-DD). Rows may span funds of one tenant; if a caller ever mixes
// tenants the batch is split per tenant so WithTenant scoping holds.
// Existing rows for the same (tenant, fund, member, date) win (WORM
// first-write-wins). A zero-unit position is still recorded — it is an
// honest observation ("this member held nothing in this fund that day").
func (r *HoldingSnapshotRepo) SnapshotHoldings(asOfDate string, rows []funds.HoldingSnapshot) error {
	if r == nil || r.db == nil || len(rows) == 0 {
		return nil
	}
	byTenant := map[string][]funds.HoldingSnapshot{}
	for _, row := range rows {
		byTenant[row.TenantID] = append(byTenant[row.TenantID], row)
	}
	for tenantID, trows := range byTenant {
		if err := r.db.WithTenant(context.Background(), tenantID, func(tx *sql.Tx) error {
			return insertHoldingSnapshots(tx, tenantID, asOfDate, trows)
		}); err != nil {
			return err
		}
	}
	return nil
}

// insertHoldingSnapshots bulk-appends the batch inside one transaction.
func insertHoldingSnapshots(tx *sql.Tx, tenantID, asOfDate string, rows []funds.HoldingSnapshot) error {
	const cols = 5
	var sb strings.Builder
	sb.WriteString(`INSERT INTO unit_holding_snapshot
		(tenant_id, member_id, fund_id, units_raw, as_of_date, source) VALUES `)
	args := make([]any, 0, len(rows)*cols)
	for i, row := range rows {
		if i > 0 {
			sb.WriteByte(',')
		}
		n := i * cols
		sb.WriteString("($" + strconv.Itoa(n+1) + "::text,$" + strconv.Itoa(n+2) +
			"::text,$" + strconv.Itoa(n+3) + "::text,$" + strconv.Itoa(n+4) +
			"::bigint,$" + strconv.Itoa(n+5) + "::date,'nav')")
		args = append(args, tenantID, row.RsaID, row.FundID, int64(row.Units), asOfDate)
	}
	sb.WriteString(` ON CONFLICT (tenant_id, fund_id, member_id, as_of_date) DO NOTHING`)
	_, err := tx.Exec(sb.String(), args...)
	return err
}

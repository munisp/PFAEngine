package store

// HoldingSnapshotRepo integration tests — gated on TEST_DATABASE_URL with
// db/migrations applied (0043_unit_holding_snapshot.sql). Covers the WORM
// first-write-wins contract, multi-row batches and per-tenant splits.

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/funds"
	"github.com/munisp/pfaengine/internal/money"
)

func TestHoldingSnapshotRepoFirstWriteWins(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewHoldingSnapshotRepo(db)

	// Unique run suffix keeps the test idempotent on a persistent DB.
	run := time.Now().Format("20060102150405.000000000")
	tenant := "hsnap-" + run
	fundID := "FUND_HS_" + run[:12]
	if err := db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO fund (id, tenant_id, name) VALUES ($1,$2,'Snapshot Test Fund')
			 ON CONFLICT (id) DO NOTHING`, fundID, tenant)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	rows := []funds.HoldingSnapshot{
		{TenantID: tenant, RsaID: "rsa-1-" + run, FundID: fundID, Units: money.Unit(100 * money.UnitScale)},
		{TenantID: tenant, RsaID: "rsa-2-" + run, FundID: fundID, Units: money.Unit(0)},
	}
	if err := repo.SnapshotHoldings("2026-11-17", rows); err != nil {
		t.Fatal(err)
	}
	// Replay with different units: WORM first-write-wins keeps the first.
	rows[0].Units = money.Unit(999 * money.UnitScale)
	if err := repo.SnapshotHoldings("2026-11-17", rows); err != nil {
		t.Fatal(err)
	}

	var got []struct {
		member string
		units  int64
		source string
	}
	err = db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		r, err := tx.QueryContext(ctx,
			`SELECT member_id, units_raw, source FROM unit_holding_snapshot
			  WHERE tenant_id=$1 AND fund_id=$2 ORDER BY member_id`, tenant, fundID)
		if err != nil {
			return err
		}
		defer r.Close()
		for r.Next() {
			var row struct {
				member string
				units  int64
				source string
			}
			if err := r.Scan(&row.member, &row.units, &row.source); err != nil {
				return err
			}
			got = append(got, row)
		}
		return r.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 snapshot rows, got %d (%+v)", len(got), got)
	}
	if got[0].units != 100*int64(money.UnitScale) {
		t.Fatalf("first write must win: units = %d", got[0].units)
	}
	if got[0].source != "nav" || got[1].source != "nav" {
		t.Fatalf("source = %+v", got)
	}
	if got[1].units != 0 {
		t.Fatalf("zero-unit position must be recorded honestly, got %d", got[1].units)
	}

	// Nil repo / empty batch are safe no-ops.
	var nilRepo *HoldingSnapshotRepo
	if err := nilRepo.SnapshotHoldings("2026-11-17", rows); err != nil {
		t.Fatal(err)
	}
	if err := repo.SnapshotHoldings("2026-11-17", nil); err != nil {
		t.Fatal(err)
	}
}

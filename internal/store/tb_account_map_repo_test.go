package store

// Wave 16 Track A (0036_tb_account_map.sql): TBAccountMapRepo tests.
// Nil-safety is exercised without a database; the round-trip is gated on
// TEST_DATABASE_URL and requires migration 0036 (tb_account_map).

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/tbledger"
)

func TestTBAccountMapRepoNilSafe(t *testing.T) {
	ctx := context.Background()
	m, err := tbledger.MappingFor("t1", ledger.Account{ID: "cash", TenantID: "t1", Type: ledger.Asset, Currency: "NGN"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*TBAccountMapRepo{nil, NewTBAccountMapRepo(nil)} {
		if err := r.UpsertMapping(ctx, "t1", m); err != nil {
			t.Fatalf("nil repo UpsertMapping: %v", err)
		}
		if _, err := r.MappingByTBID(ctx, "t1", m.TBID); err != ErrNotFound {
			t.Fatalf("nil repo MappingByTBID = %v, want ErrNotFound", err)
		}
		ms, err := r.Mappings(ctx, "t1")
		if err != nil || ms != nil {
			t.Fatalf("nil repo Mappings = %v, %v", ms, err)
		}
	}
}

func TestTBAccountMapRepoRoundTrip(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewTBAccountMapRepo(db)
	ctx := context.Background()

	// Run-scoped tenant keeps the test idempotent on a persistent database.
	tenant := fmt.Sprintf("t-tbmap-%d", time.Now().UnixNano())

	cash, err := tbledger.MappingFor(tenant, ledger.Account{ID: "cash", TenantID: tenant, Type: ledger.Asset, Currency: "NGN"})
	if err != nil {
		t.Fatal(err)
	}
	rsa, err := tbledger.MappingFor(tenant, ledger.Account{ID: "rsa", TenantID: tenant, Type: ledger.Liability, Currency: "NGN"})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []tbledger.Mapping{cash, rsa} {
		if err := repo.UpsertMapping(ctx, tenant, m); err != nil {
			t.Fatal(err)
		}
	}

	// Reverse lookup resolves both directions of identity.
	back, err := repo.MappingByTBID(ctx, tenant, cash.TBID)
	if err != nil {
		t.Fatal(err)
	}
	if back.AccountID != "cash" || back.TenantID != tenant || back.TBLedger != int(tbledger.LedgerNGN) || back.Currency != "NGN" {
		t.Fatalf("reverse lookup lost fields: %+v", back)
	}
	if _, err := repo.MappingByTBID(ctx, tenant, "00000000000000000000000000000000"); err != ErrNotFound {
		t.Fatalf("unknown tb_id = %v, want ErrNotFound", err)
	}

	// Forward listing is ordered and complete.
	ms, err := repo.Mappings(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].AccountID != "cash" || ms[1].AccountID != "rsa" {
		t.Fatalf("Mappings = %+v", ms)
	}

	// Idempotent upsert: re-deriving and re-upserting changes nothing.
	if err := repo.UpsertMapping(ctx, tenant, cash); err != nil {
		t.Fatal(err)
	}
	ms, err = repo.Mappings(ctx, tenant)
	if err != nil || len(ms) != 2 {
		t.Fatalf("re-upsert duplicated rows: %+v, %v", ms, err)
	}

	// Collision alarm: a DIFFERENT account claiming cash's tb_id must
	// violate the unique (tenant_id, tb_id) constraint.
	clash := rsa
	clash.TBID = cash.TBID
	if err := repo.UpsertMapping(ctx, tenant, clash); err == nil {
		t.Fatal("tb_id collision must surface as a unique-key violation")
	}

	// Tenant isolation: another tenant sees nothing.
	other, err := repo.Mappings(ctx, tenant+"-other")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("tenant leak: %+v", other)
	}
}

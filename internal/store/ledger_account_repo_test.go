package store

// Wave 5 (0017_ledger_hardening.sql): LedgerAccountRepo tests. Nil-safety
// is exercised without a database; the round-trip is gated on
// TEST_DATABASE_URL and requires migrations through 0017 (ledger_account).

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
)

func TestLedgerAccountRepoNilSafe(t *testing.T) {
	ctx := context.Background()
	a := ledger.Account{ID: "cash", TenantID: "t1", Name: "Cash", Type: ledger.Asset, Currency: "NGN"}
	for _, r := range []*LedgerAccountRepo{nil, NewLedgerAccountRepo(nil)} {
		if err := r.UpsertAccount(ctx, "t1", a); err != nil {
			t.Fatalf("nil repo UpsertAccount: %v", err)
		}
		accts, err := r.Accounts(ctx, "t1")
		if err != nil || accts != nil {
			t.Fatalf("nil repo Accounts = %v, %v", accts, err)
		}
	}
}

func TestLedgerAccountRepoRoundTrip(t *testing.T) {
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
	repo := NewLedgerAccountRepo(db)

	// Run-scoped tenant keeps the test idempotent on a persistent database
	// (ledger_account is intentionally NOT WORM, but nothing here deletes).
	tenant := fmt.Sprintf("t-accttest-%d", time.Now().UnixNano())

	cash := ledger.Account{ID: "cash", TenantID: tenant, Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"}
	rsa := ledger.Account{ID: "rsa", TenantID: tenant, Name: "Member RSA", Type: ledger.Liability, Currency: "NGN"}
	for _, a := range []ledger.Account{cash, rsa} {
		if err := repo.UpsertAccount(ctx, tenant, a); err != nil {
			t.Fatal(err)
		}
	}
	accts, err := repo.Accounts(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(accts) != 2 || accts[0].ID != "cash" || accts[1].ID != "rsa" {
		t.Fatalf("Accounts = %+v", accts)
	}
	if accts[0].Type != ledger.Asset || accts[0].Name != "Custody Cash" || accts[0].Currency != "NGN" {
		t.Fatalf("account round-trip lost fields: %+v", accts[0])
	}
	if accts[0].TenantID != tenant {
		t.Fatalf("tenant lost: %+v", accts[0])
	}

	// Idempotent upsert: corrects the type (backfill rows are 'UNKNOWN')
	// without duplicating the row.
	fixed := cash
	fixed.Type = ledger.Suspense
	if err := repo.UpsertAccount(ctx, tenant, fixed); err != nil {
		t.Fatal(err)
	}
	accts, err = repo.Accounts(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(accts) != 2 || accts[0].Type != ledger.Suspense {
		t.Fatalf("upsert did not correct type: %+v", accts[0])
	}
	if accts[0].Name != "Custody Cash" {
		t.Fatalf("upsert clobbered metadata: %+v", accts[0])
	}

	// Tenant isolation: another tenant sees nothing.
	other, err := repo.Accounts(ctx, tenant+"-other")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("tenant leak: %+v", other)
	}
}

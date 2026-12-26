package store

// Wave 20 Track A: PPP account registry persistence —
// micropension_account (db/migrations/0041_micropension.sql) round-trips
// SaveAccount/LoadAccounts, and the guarded upsert keeps the terminal
// CPS conversion unresurrectable. Live-DB coverage is gated on
// TEST_DATABASE_URL with migrations applied through 0041.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
)

func openMicroRepo(t *testing.T) (*MicroRepo, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tenant := "microacct-repo-" + time.Now().Format("20060102150405.000000000")
	// person.id is a GLOBAL primary key while the test mints deterministic
	// person rows for the FK: wipe prior test rows scoped to the
	// microacct-repo- test-tenant prefix, never real data.
	for _, q := range []string{
		`DELETE FROM micropension_account WHERE tenant_id LIKE 'microacct-repo-%'`,
		`DELETE FROM person WHERE tenant_id LIKE 'microacct-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"microacct-repo-p1", "microacct-repo-p2"} {
		if _, err := db.sql.ExecContext(context.Background(), `
			INSERT INTO person (id, tenant_id, full_name, dob) VALUES ($1, $2, 'PPP Saver', '1990-01-01')
			ON CONFLICT (id) DO NOTHING`, id, tenant); err != nil {
			t.Fatal(err)
		}
	}
	return NewMicroRepo(db), tenant
}

func TestMicroRepoNilSafe(t *testing.T) {
	var repo *MicroRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	row := micropension.AccountRow{TenantID: "t", PersonID: "p", Account: micropension.Account{}}
	if err := repo.SaveAccount(ctx, row); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadAccounts(ctx, "t")
	if err != nil || rows != nil {
		t.Fatalf("nil LoadAccounts = %v, %v", rows, err)
	}
}

func TestMicroRepoRoundTrip(t *testing.T) {
	repo, tenant := openMicroRepo(t)
	ctx := context.Background()
	opened := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	acct, err := micropension.OpenWithSplit(opened, 40)
	if err != nil {
		t.Fatal(err)
	}
	acct.OwnerID = "microacct-repo-p1"
	acct.Contribute(money.NGN(10000), opened.AddDate(0, 0, 1))
	acct.Contribute(money.NGN(2000), opened.AddDate(0, 0, 2))
	wdAt := opened.AddDate(0, 4, 0)
	if err := acct.WithdrawContingent(money.NGN(500), wdAt); err != nil {
		t.Fatal(err)
	}

	row := micropension.AccountRow{TenantID: tenant, PersonID: "microacct-repo-p1", Account: *acct}
	if err := repo.SaveAccount(ctx, row); err != nil {
		t.Fatal(err)
	}
	// Idempotent replay: re-saving the same row converges.
	if err := repo.SaveAccount(ctx, row); err != nil {
		t.Fatal(err)
	}

	rows, err := repo.LoadAccounts(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("LoadAccounts = %d rows, want 1", len(rows))
	}
	got := rows[0].Account
	if got.Contingent != acct.Contingent || got.Retirement != acct.Retirement {
		t.Fatalf("balances: got %d/%d want %d/%d", got.Contingent, got.Retirement, acct.Contingent, acct.Retirement)
	}
	if !got.OpenedAt.Equal(opened) || got.SplitPct() != 40 {
		t.Fatalf("seasoning/split: %+v", got)
	}
	if !got.LastContingentWithdrawal.Equal(wdAt) {
		t.Fatalf("cadence clock: got %v want %v", got.LastContingentWithdrawal, wdAt)
	}
	if len(got.Ledger) != len(acct.Ledger) {
		t.Fatalf("ledger: got %d want %d", len(got.Ledger), len(acct.Ledger))
	}
	if len(got.Withdrawals) != 0 {
		t.Fatalf("register must not persist on the account row: %+v", got.Withdrawals)
	}

	// A follow-up contribution upserts balances + ledger.
	if err := repo.SaveAccount(ctx, micropension.AccountRow{TenantID: tenant, PersonID: "microacct-repo-p1",
		Account: func() micropension.Account {
			a := got
			a.Contribute(money.NGN(4000), wdAt.AddDate(0, 0, 1))
			return a
		}()}); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadAccounts(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("upsert duplicated the row: %d rows", len(rows))
	}
	addC, _ := micropension.SplitAmount(money.NGN(4000), 40)
	if want := acct.Contingent + addC; rows[0].Account.Contingent != want {
		t.Fatalf("upsert balance: got %d want %d", rows[0].Account.Contingent, want)
	}
	if len(rows[0].Account.Ledger) != 3 {
		t.Fatalf("upsert ledger: got %d want 3", len(rows[0].Account.Ledger))
	}
}

func TestMicroRepoConversionGuard(t *testing.T) {
	repo, tenant := openMicroRepo(t)
	ctx := context.Background()
	opened := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	acct := micropension.Open(opened)
	acct.OwnerID = "microacct-repo-p2"
	acct.Contribute(money.NGN(10000), opened)
	acct.RecordFormalRemittance(opened)
	if err := repo.SaveAccount(ctx, micropension.AccountRow{TenantID: tenant, PersonID: "microacct-repo-p2", Account: *acct}); err != nil {
		t.Fatal(err)
	}

	// Convert (terminal) and persist.
	convertedAt := opened.AddDate(0, 2, 0)
	if _, converted, err := acct.ConvertToCPS(convertedAt); err != nil || !converted {
		t.Fatalf("convert: %v %v", converted, err)
	}
	if err := repo.SaveAccount(ctx, micropension.AccountRow{TenantID: tenant, PersonID: "microacct-repo-p2", Account: *acct}); err != nil {
		t.Fatal(err)
	}

	// A stale pre-conversion write-through must NOT resurrect the row.
	stale := micropension.Open(opened)
	stale.OwnerID = "microacct-repo-p2"
	stale.Contribute(money.NGN(10000), opened)
	if err := repo.SaveAccount(ctx, micropension.AccountRow{TenantID: tenant, PersonID: "microacct-repo-p2", Account: *stale}); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadAccounts(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("LoadAccounts = %d rows, want 1", len(rows))
	}
	got := rows[0].Account
	if !got.ConvertedToCPS || !got.ConvertedAt.Equal(convertedAt) {
		t.Fatalf("terminal conversion flipped back: %+v", got)
	}
	if got.Contingent != 0 || got.Retirement != 0 {
		t.Fatalf("converted balances resurrected: %+v", got)
	}
	if len(got.Ledger) != 1 {
		// The conversion row carried the one contribution; the stale
		// replay must not shrink/rewrite it either.
		t.Fatalf("ledger rewritten by stale save: %+v", got.Ledger)
	}
}

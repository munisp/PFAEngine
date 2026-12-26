package main

// Wave 20 Track A (NFR-10): PPP account durability — hermetic coverage
// of the member-svc write-through + boot restore wiring
// (micropension_account, db/migrations/0041_micropension.sql) behind a
// fake micropension.MicroRepo: durability round-trip (write → "restart"
// → restore → state matches), idempotent replays, and the terminal CPS
// conversion never resurrecting.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
)

// fakeMicroRepo is the hermetic micropension.MicroRepo double: one row
// per (tenant, person), mirroring the repo's upsert semantics.
type fakeMicroRepo struct {
	mu    sync.Mutex
	rows  map[string]micropension.AccountRow
	saves int
}

func newFakeMicroRepo() *fakeMicroRepo {
	return &fakeMicroRepo{rows: map[string]micropension.AccountRow{}}
}

func (f *fakeMicroRepo) SaveAccount(_ context.Context, row micropension.AccountRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	f.rows[row.TenantID+"|"+row.PersonID] = row
	return nil
}

func (f *fakeMicroRepo) LoadAccounts(_ context.Context, tenantID string) ([]micropension.AccountRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []micropension.AccountRow
	for _, row := range f.rows {
		if row.TenantID == tenantID {
			out = append(out, row)
		}
	}
	return out, nil
}

func (f *fakeMicroRepo) row(t *testing.T, tenant, personID string) micropension.AccountRow {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[tenant+"|"+personID]
	if !ok {
		t.Fatalf("fake repo: no row for %s/%s", tenant, personID)
	}
	return row
}

// seedMicroAccount opens a funded, seasoned PPP account (default split)
// in d.micro under the lock, mirroring how the route tests seed accounts.
func seedMicroAccount(t *testing.T, d *deps, personID string, opened time.Time) *micropension.Account {
	t.Helper()
	acct, err := micropension.OpenWithSplit(opened, 40)
	if err != nil {
		t.Fatal(err)
	}
	acct.OwnerID = personID
	acct.Contribute(money.NGN(10000), opened.AddDate(0, 0, 1))
	acct.Contribute(money.NGN(2000), opened.AddDate(0, 0, 2))
	d.microMu.Lock()
	d.micro[personID] = acct
	d.microMu.Unlock()
	return acct
}

func TestMicroAccountDurabilityRoundTrip(t *testing.T) {
	tenant := "t1"
	opened := time.Now().UTC().AddDate(0, -4, 0)

	// --- process 1: open + withdraw via the live route (write-through) ---
	d1 := newTestDeps()
	repo := newFakeMicroRepo()
	d1.microAcctRepo = repo
	h := d1.handler()
	acct := seedMicroAccount(t, d1, "p-1", opened)

	rr := doRole(t, h, http.MethodPost, "/api/v1/members/p-1/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":50000}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("withdraw status = %d (%s)", rr.Code, rr.Body.String())
	}
	// The route wrote the whole account row through (reduced contingent
	// balance, advanced cadence clock).
	wantContingent := acct.Contingent // after the withdrawal
	persisted := repo.row(t, tenant, "p-1")
	if persisted.Account.Contingent != wantContingent {
		t.Fatalf("write-through contingent = %d, want %d", persisted.Account.Contingent, wantContingent)
	}
	if persisted.Account.LastContingentWithdrawal.IsZero() {
		t.Fatal("write-through lost the cadence clock")
	}

	// --- process 2 ("restart"): fresh deps, boot restore DB-wins ---
	d2 := newTestDeps()
	d2.microAcctRepo = repo
	if err := d2.restoreMicroAccounts(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	d2.microMu.Lock()
	got := d2.micro["p-1"]
	d2.microMu.Unlock()
	if got == nil {
		t.Fatal("account not restored")
	}
	if got.Contingent != wantContingent || got.Retirement != acct.Retirement {
		t.Fatalf("restored balances %d/%d, want %d/%d",
			got.Contingent, got.Retirement, wantContingent, acct.Retirement)
	}
	if got.SplitPct() != 40 {
		t.Fatalf("restored split = %d, want 40", got.SplitPct())
	}
	if !got.OpenedAt.Equal(acct.OpenedAt) || !got.FirstContribution.Equal(acct.FirstContribution) {
		t.Fatalf("seasoning clocks lost: %+v", got)
	}
	if got.LastContingentWithdrawal.IsZero() {
		t.Fatal("cadence clock lost across restart")
	}
	if len(got.Ledger) != 2 {
		t.Fatalf("restored ledger = %d entries, want 2", len(got.Ledger))
	}
	// The cadence clock still gates after the restart: an immediate
	// second withdrawal is rejected exactly as pre-restart.
	d2.microMu.Lock()
	cadErr := got.WithdrawContingent(money.NGN(100), time.Now().UTC())
	d2.microMu.Unlock()
	if cadErr != micropension.ErrWithdrawalCadence {
		t.Fatalf("cadence after restore = %v, want ErrWithdrawalCadence", cadErr)
	}

	// --- idempotent replays: re-restore and re-save converge ---
	if err := d2.restoreMicroAccounts(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	d2.microMu.Lock()
	again := d2.micro["p-1"]
	d2.microMu.Unlock()
	if again.Contingent != wantContingent || len(again.Ledger) != 2 {
		t.Fatalf("re-restore not idempotent: %+v", again)
	}
	d2.persistMicroAccount(context.Background(), tenant, "p-1", *again)
	d2.persistMicroAccount(context.Background(), tenant, "p-1", *again)
	rows, err := repo.LoadAccounts(context.Background(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("replay duplicated rows: %d", len(rows))
	}
}

func TestMicroAccountRestoreTerminalConversion(t *testing.T) {
	tenant := "t1"
	opened := time.Now().UTC().AddDate(0, -3, 0)

	// process 1: fund, observe a formal remittance, convert, persist.
	d1 := newTestDeps()
	repo := newFakeMicroRepo()
	d1.microAcctRepo = repo
	acct := seedMicroAccount(t, d1, "p-2", opened)
	acct.RecordFormalRemittance(opened)
	convertedAt := opened.AddDate(0, 2, 0)
	if _, converted, err := acct.ConvertToCPS(convertedAt); err != nil || !converted {
		t.Fatalf("convert: %v %v", converted, err)
	}
	d1.persistMicroAccount(context.Background(), tenant, "p-2", *acct)

	// process 2: a stale pre-conversion in-memory copy must never
	// resurrect — the durable converted row wins.
	d2 := newTestDeps()
	d2.microAcctRepo = repo
	stale := micropension.Open(opened)
	stale.OwnerID = "p-2"
	stale.Contingent, stale.Retirement = money.NGN(99999), money.NGN(99999)
	d2.micro["p-2"] = stale
	if err := d2.restoreMicroAccounts(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	got := d2.micro["p-2"]
	if !got.ConvertedToCPS || !got.ConvertedAt.Equal(convertedAt) {
		t.Fatalf("terminal conversion lost: %+v", got)
	}
	if got.Contingent != 0 || got.Retirement != 0 {
		t.Fatalf("converted balances resurrected: %+v", got)
	}
	if err := got.ContributeSupplementary(money.NGN(100), convertedAt.AddDate(0, 0, 1), micropension.SourceFormalDirect, false); err != micropension.ErrConverted {
		t.Fatalf("contribution after restore = %v, want ErrConverted", err)
	}
}

func TestMicroAccountPersistNilSafe(t *testing.T) {
	// Nil repo = in-memory mode: write-through and restore are no-ops.
	d := newTestDeps()
	acct := micropension.Open(time.Now().UTC())
	d.persistMicroAccount(context.Background(), "t1", "p-nil", *acct)
	if err := d.restoreMicroAccounts(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.micro["p-nil"]; ok {
		t.Fatal("nil-repo restore must be a no-op")
	}
}

package micropension

// Wave 20 Track A (NFR-10): RestoreAccounts (DB-wins boot restore of the
// durable PPP account registry) semantics — round-trip state fidelity,
// register preservation, in-memory-only accounts kept, and the terminal
// CPS-conversion state surviving restore.

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestRestoreAccountsRoundTrip(t *testing.T) {
	opened := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	// Build a live account: open, contribute twice, withdraw once.
	live, err := OpenWithSplit(opened, 40)
	if err != nil {
		t.Fatal(err)
	}
	live.OwnerID = "p-1"
	live.Contribute(money.NGN(10000), opened.AddDate(0, 0, 1))
	live.Contribute(money.NGN(2000), opened.AddDate(0, 0, 2))
	wdAt := opened.AddDate(0, 4, 0)
	if err := live.WithdrawContingent(money.NGN(500), wdAt); err != nil {
		t.Fatal(err)
	}

	// Write-through captures the row; a fresh process restores it.
	row := AccountRow{TenantID: "t1", PersonID: "p-1", Account: *live}
	fresh := map[string]*Account{}
	RestoreAccounts(fresh, []AccountRow{row})

	got := fresh["p-1"]
	if got == nil {
		t.Fatal("restored account missing")
	}
	if got.Contingent != live.Contingent || got.Retirement != live.Retirement {
		t.Fatalf("balances: got %d/%d want %d/%d",
			got.Contingent, got.Retirement, live.Contingent, live.Retirement)
	}
	if !got.OpenedAt.Equal(opened) || !got.FirstContribution.Equal(live.FirstContribution) {
		t.Fatalf("seasoning clocks: %+v", got)
	}
	if got.SplitPct() != 40 {
		t.Fatalf("split override: got %d want 40", got.SplitPct())
	}
	if !got.LastContingentWithdrawal.Equal(wdAt) {
		t.Fatalf("cadence clock: got %v want %v", got.LastContingentWithdrawal, wdAt)
	}
	if len(got.Ledger) != len(live.Ledger) {
		t.Fatalf("ledger: got %d entries want %d", len(got.Ledger), len(live.Ledger))
	}
	// The account row does not carry the withdrawal register — it
	// restores separately (RestoreWithdrawals).
	if len(got.Withdrawals) != 0 {
		t.Fatalf("account row must not carry the register: %+v", got.Withdrawals)
	}
	// The cadence clock still gates: an immediate second withdrawal must
	// fail exactly as it would have before the restart.
	if err := got.WithdrawContingent(money.NGN(100), wdAt.Add(time.Hour)); err != ErrWithdrawalCadence {
		t.Fatalf("cadence after restore = %v, want ErrWithdrawalCadence", err)
	}
}

func TestRestoreAccountsPreservesRegisterAndUnknownAccounts(t *testing.T) {
	existing := &Account{OwnerID: "p-1", Withdrawals: []Withdrawal{
		{ID: "p-1-cw-1", Amount: money.NGN(100), RequestedAt: time.Now(), DueAt: time.Now().Add(24 * time.Hour)},
	}}
	stray := &Account{OwnerID: "p-9", Contingent: money.NGN(50)}
	accounts := map[string]*Account{"p-1": existing, "p-9": stray}

	row := AccountRow{TenantID: "t1", PersonID: "p-1", Account: Account{
		OwnerID: "p-1", Contingent: money.NGN(7000), Retirement: money.NGN(3000),
	}}
	RestoreAccounts(accounts, []AccountRow{row})

	// DB-wins for p-1 balances, but the in-memory register survives until
	// the durable withdrawal rows overlay it (degraded write-through must
	// not drop open payouts).
	got := accounts["p-1"]
	if got.Contingent != money.NGN(7000) || got.Retirement != money.NGN(3000) {
		t.Fatalf("DB-wins balances: %+v", got)
	}
	if len(got.Withdrawals) != 1 || got.Withdrawals[0].ID != "p-1-cw-1" {
		t.Fatalf("register not preserved: %+v", got.Withdrawals)
	}
	// In-memory-only accounts the durable store does not know are kept.
	if accounts["p-9"] != stray {
		t.Fatalf("unknown account clobbered: %+v", accounts["p-9"])
	}
}

func TestRestoreAccountsTerminalConversionSurvives(t *testing.T) {
	opened := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	live := Open(opened)
	live.OwnerID = "p-2"
	live.Contribute(money.NGN(10000), opened)
	live.RecordFormalRemittance(opened)
	convertedAt := opened.AddDate(0, 2, 0)
	conv, converted, err := live.ConvertToCPS(convertedAt)
	if err != nil || !converted {
		t.Fatalf("convert: %v %v %v", conv, converted, err)
	}

	// Restart: the durable row restores the TERMINAL conversion state; a
	// stale pre-conversion in-memory copy never resurrects.
	stale := &Account{OwnerID: "p-2", Contingent: money.NGN(99999), Retirement: money.NGN(99999)}
	accounts := map[string]*Account{"p-2": stale}
	RestoreAccounts(accounts, []AccountRow{
		{TenantID: "t1", PersonID: "p-2", Account: *live},
	})
	got := accounts["p-2"]
	if !got.ConvertedToCPS || !got.ConvertedAt.Equal(convertedAt) {
		t.Fatalf("conversion state lost: %+v", got)
	}
	if got.Contingent != 0 || got.Retirement != 0 {
		t.Fatalf("converted balances resurrected: %+v", got)
	}
	if err := got.ContributeSupplementary(money.NGN(100), convertedAt.AddDate(0, 0, 1), SourceFormalDirect, false); err != ErrConverted {
		t.Fatalf("contribution after restore = %v, want ErrConverted", err)
	}
	// Re-restore is idempotent: replaying the same rows changes nothing.
	RestoreAccounts(accounts, []AccountRow{{TenantID: "t1", PersonID: "p-2", Account: *live}})
	if again := accounts["p-2"]; !again.ConvertedToCPS || again.Contingent != 0 {
		t.Fatalf("replay not idempotent: %+v", again)
	}
}

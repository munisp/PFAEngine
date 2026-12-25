package vc

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestContributeSplitAndLedger(t *testing.T) {
	opened := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(money.NGN(20000), opened)
	if a.Contingent != money.NGN(10000) || a.Fixed != money.NGN(10000) {
		t.Fatalf("split: %+v", a)
	}
	// Odd kobo mirrors the PPP engine's SplitAmount (Wave 13: MulKobo
	// rounds half away from zero, fixed re-derived as the remainder):
	// 101×50% = 50.5 → 51 contingent, 50 fixed.
	a.Contribute(money.Kobo(101), opened)
	if a.Contingent != money.NGN(10000)+51 || a.Fixed != money.NGN(10000)+50 {
		t.Fatalf("odd split: %+v", a)
	}
	if len(a.Ledger) != 2 || a.Ledger[0].Amount != money.NGN(20000) {
		t.Fatalf("ledger: %+v", a.Ledger)
	}
}

func TestWithdrawContingentPPPDeemed(t *testing.T) {
	// Post-PPP lodgments (2026 > PPPEffective 2025-09-01) are deemed PPP
	// sub-balances: contingent access follows the PPP rule — 3 months
	// after account opening — not the grandfathered 1-year lock.
	opened := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(money.NGN(20000), opened)

	// 2 months in: still inside PPP seasoning.
	if err := a.WithdrawContingent(money.NGN(5000), opened.AddDate(0, 2, 0)); !errors.Is(err, ErrAccessLock) {
		t.Fatalf("expected access lock inside seasoning, got %v", err)
	}
	// 3 months after opening: PPP-deemed contingent is accessible.
	if err := a.WithdrawContingent(money.NGN(5000), opened.AddDate(0, 3, 0)); err != nil {
		t.Fatalf("PPP-seasoned withdrawal: %v", err)
	}
	if a.Contingent != money.NGN(5000) {
		t.Fatalf("balance %s", a.Contingent.Naira())
	}
	if a.ContingentWithdrawn != money.NGN(5000) {
		t.Fatalf("withdrawal attribution: %+v", a)
	}
	// Fixed is never accessible through contingent withdrawal.
	if err := a.WithdrawContingent(a.Contingent+1, opened.AddDate(2, 0, 0)); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("expected insufficient, got %v", err)
	}
	if a.Fixed != money.NGN(10000) {
		t.Fatal("fixed balance changed")
	}
}

func TestWithdrawContingentLegacyGrandfathered(t *testing.T) {
	// Pre-PPP lodgments keep the Jun-2024 rule: contingent access only
	// from 1 year after account opening.
	opened := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(money.NGN(20000), opened) // legacy (before 2025-09-01)

	// 6 months in: past PPP seasoning but legacy lock still applies.
	if err := a.WithdrawContingent(money.NGN(5000), opened.AddDate(0, 6, 0)); !errors.Is(err, ErrAccessLock) {
		t.Fatalf("expected legacy access lock, got %v", err)
	}
	// Exactly 1 year: grandfathered access.
	if err := a.WithdrawContingent(money.NGN(5000), opened.AddDate(1, 0, 0)); err != nil {
		t.Fatalf("grandfathered 1-year withdrawal: %v", err)
	}
	if a.Contingent != money.NGN(5000) {
		t.Fatalf("balance %s", a.Contingent.Naira())
	}
}

func TestDeemedBalances(t *testing.T) {
	opened := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(money.NGN(10000), opened)                                      // legacy: 5,000 / 5,000
	a.Contribute(money.NGN(6000), time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)) // PPP-deemed: 3,000 / 3,000

	d := a.DeemedBalances()
	if d.LegacyContingent != money.NGN(5000) || d.LegacyFixed != money.NGN(5000) {
		t.Fatalf("legacy split: %+v", d)
	}
	if d.PPPContingent != money.NGN(3000) || d.PPPRetirement != money.NGN(3000) {
		t.Fatalf("ppp split: %+v", d)
	}

	// Withdrawals consume the legacy contingent first.
	if err := a.WithdrawContingent(money.NGN(6000), opened.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	d = a.DeemedBalances()
	if d.LegacyContingent != 0 || d.PPPContingent != money.NGN(2000) {
		t.Fatalf("legacy-first attribution: %+v", d)
	}
	if a.Contingent != money.NGN(2000) {
		t.Fatalf("pooled contingent: %s", a.Contingent.Naira())
	}

	// Account with no ledger (pre-ledger persisted data) is fully legacy.
	b := &Account{Contingent: money.NGN(100), Fixed: money.NGN(200)}
	if db := b.DeemedBalances(); db.LegacyContingent != money.NGN(100) || db.LegacyFixed != money.NGN(200) {
		t.Fatalf("ledger-less account must be fully legacy: %+v", db)
	}
}

func TestMixedAccessRules(t *testing.T) {
	// A member with BOTH legacy and PPP-deemed VC: each sub-balance obeys
	// its own access rule.
	opened := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(money.NGN(10000), opened)                                      // legacy contingent 5,000
	a.Contribute(money.NGN(6000), time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)) // PPP contingent 3,000

	// 4 months after opening: PPP-deemed (3,000) accessible, legacy
	// (5,000) still locked until 1 year.
	at := opened.AddDate(0, 4, 0)
	if err := a.WithdrawContingent(money.NGN(3001), at); !errors.Is(err, ErrAccessLock) {
		t.Fatalf("expected access lock above PPP-deemed portion, got %v", err)
	}
	if err := a.WithdrawContingent(money.NGN(3000), at); err != nil {
		t.Fatalf("PPP-deemed withdrawal: %v", err)
	}
	// After 1 year the legacy remainder unlocks.
	if err := a.WithdrawContingent(money.NGN(5000), opened.AddDate(1, 0, 0)); err != nil {
		t.Fatalf("legacy withdrawal at 1 year: %v", err)
	}
	if a.Contingent != 0 {
		t.Fatalf("balance %s", a.Contingent.Naira())
	}
}

func TestTaxableIncome(t *testing.T) {
	cases := []struct {
		years int
		want  money.Kobo
	}{
		{0, money.NGN(50000)},
		{4, money.NGN(50000)},
		{5, 0},
		{10, 0},
	}
	for _, tc := range cases {
		if got := TaxableIncome(money.NGN(50000), tc.years); got != tc.want {
			t.Fatalf("TaxableIncome(_, %d) = %s, want %s", tc.years, got.Naira(), tc.want.Naira())
		}
	}
}

func TestEFCCReportable(t *testing.T) {
	if EFCCReportable(EFCCReportKobo - 1) {
		t.Fatal("below threshold must not report")
	}
	if !EFCCReportable(EFCCReportKobo) {
		t.Fatal("exactly ₦5m must report")
	}
	if !EFCCReportable(money.NGN(6000000)) {
		t.Fatal("above threshold must report")
	}
}

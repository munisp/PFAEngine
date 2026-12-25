package micropension

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestContributeSplit(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(t0)
	// Sep-2025 PPP split: 50% contingent / 50% retirement (was 40/60).
	a.Contribute(money.NGN(10000), t0) // 5,000 / 5,000
	if a.Contingent != money.NGN(5000) || a.Retirement != money.NGN(5000) {
		t.Fatalf("split: %+v", a)
	}
	if !a.OpenedAt.Equal(t0) {
		t.Fatal("opened-at not recorded")
	}
	if !a.FirstContribution.Equal(t0) {
		t.Fatal("first contribution not recorded")
	}
	// Odd kobo: MulKobo rounds half away from zero (101×50% = 50.5 → 51
	// contingent) and the retirement share is the exact remainder.
	a.Contribute(money.Kobo(101), t0.AddDate(0, 0, 1)) // 51 -> contingent, 50 -> retirement
	if a.Contingent != money.NGN(5000)+51 || a.Retirement != money.NGN(5000)+50 {
		t.Fatalf("odd split: %+v", a)
	}
	if !a.FirstContribution.Equal(t0) {
		t.Fatal("first contribution must not move")
	}
	if !a.OpenedAt.Equal(t0) {
		t.Fatal("opened-at must not move")
	}
	if len(a.Ledger) != 2 || a.Ledger[0].Source != SourceInformal {
		t.Fatalf("ledger: %+v", a.Ledger)
	}
}

func TestWithdrawContingentSeasoningAnchor(t *testing.T) {
	// Seasoning anchors to account OPENING (Sep-2025), not first
	// contribution: open the account, contribute 2 months later, and the
	// contingent portion is accessible 3 months after opening.
	opened := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(opened)
	a.Contribute(money.NGN(10000), opened.AddDate(0, 2, 0))

	// Too early: 2 months after opening.
	if err := a.WithdrawContingent(money.NGN(1000), opened.AddDate(0, 2, 0)); !errors.Is(err, ErrSeasoning) {
		t.Fatalf("expected seasoning error, got %v", err)
	}
	// Exactly 3 months after OPENING: allowed even though the first (and
	// only) contribution was 2 months in.
	if err := a.WithdrawContingent(money.NGN(1000), opened.AddDate(0, 3, 0)); err != nil {
		t.Fatalf("3-month withdrawal: %v", err)
	}
	if a.Contingent != money.NGN(4000) {
		t.Fatalf("balance %s", a.Contingent.Naira())
	}
}

func TestWithdrawContingentLegacyBackfill(t *testing.T) {
	// Zero-value accounts (persisted before OpenedAt existed, or created
	// as &Account{}) fall back to first-contribution anchoring, and the
	// first contribution backfills OpenedAt.
	var a Account
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a.Contribute(money.NGN(10000), t0)
	if !a.OpenedAt.Equal(t0) {
		t.Fatal("legacy account must backfill opened-at from first contribution")
	}
	if err := a.WithdrawContingent(money.NGN(1000), t0.AddDate(0, 2, 0)); !errors.Is(err, ErrSeasoning) {
		t.Fatalf("expected seasoning error, got %v", err)
	}
	if err := a.WithdrawContingent(money.NGN(1000), t0.AddDate(0, 3, 0)); err != nil {
		t.Fatalf("3-month withdrawal: %v", err)
	}
}

func TestWithdrawContingentWeeklyCadence(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(t0)
	a.Contribute(money.NGN(10000), t0)
	first := t0.AddDate(0, 3, 0)
	if err := a.WithdrawContingent(money.NGN(500), first); err != nil {
		t.Fatal(err)
	}
	// 6 days later: too soon.
	if err := a.WithdrawContingent(money.NGN(500), first.Add(6*24*time.Hour)); !errors.Is(err, ErrWithdrawalCadence) {
		t.Fatalf("expected cadence error, got %v", err)
	}
	// 7 days later: allowed.
	if err := a.WithdrawContingent(money.NGN(500), first.Add(7*24*time.Hour)); err != nil {
		t.Fatalf("weekly withdrawal: %v", err)
	}
	if a.Contingent != money.NGN(4000) {
		t.Fatalf("balance %s", a.Contingent.Naira())
	}
}

func TestWithdrawContingentLimits(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(t0)
	a.Contribute(money.NGN(1000), t0)
	at := t0.AddDate(0, 4, 0)
	if err := a.WithdrawContingent(a.Contingent+1, at); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("expected insufficient, got %v", err)
	}
	if err := a.WithdrawContingent(0, at); !errors.Is(err, ErrNonPositive) {
		t.Fatalf("expected non-positive, got %v", err)
	}
	// Retirement balance is never touchable via contingent withdrawal.
	if a.Retirement != money.NGN(500) {
		t.Fatalf("retirement balance changed: %+v", a)
	}
}

func TestWithdrawBeforeAnyContribution(t *testing.T) {
	a := Open(time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC))
	if err := a.WithdrawContingent(money.NGN(1), time.Now()); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("expected insufficient on empty account, got %v", err)
	}
}

func TestContributeSupplementary(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	a := Open(t0)

	// Direct formal-sector supplementary contribution: no authorization.
	if err := a.ContributeSupplementary(money.NGN(5000), t0, SourceFormalDirect, false); err != nil {
		t.Fatal(err)
	}
	if a.Contingent != money.NGN(2500) || a.Retirement != money.NGN(2500) {
		t.Fatalf("direct split: %+v", a)
	}
	if a.Ledger[0].Source != SourceFormalDirect {
		t.Fatalf("source not flagged: %+v", a.Ledger[0])
	}

	// Employer-remitted without written authorization: rejected.
	if err := a.ContributeSupplementary(money.NGN(5000), t0, SourceFormalEmployer, false); !errors.Is(err, ErrEmployerAuthorization) {
		t.Fatalf("expected authorization error, got %v", err)
	}
	// Employer-remitted with authorization: allowed, same 50/50 split,
	// no withdrawal-rule change.
	if err := a.ContributeSupplementary(money.NGN(5000), t0, SourceFormalEmployer, true); err != nil {
		t.Fatal(err)
	}
	if a.Contingent != money.NGN(5000) || a.Retirement != money.NGN(5000) {
		t.Fatalf("employer split: %+v", a)
	}
	if a.Ledger[1].Source != SourceFormalEmployer {
		t.Fatalf("source not flagged: %+v", a.Ledger[1])
	}

	// Bad source and bad amount.
	if err := a.ContributeSupplementary(money.NGN(100), t0, SourceInformal, false); err == nil {
		t.Fatal("expected error for informal source via supplementary path")
	}
	if err := a.ContributeSupplementary(0, t0, SourceFormalDirect, false); !errors.Is(err, ErrNonPositive) {
		t.Fatalf("expected non-positive, got %v", err)
	}
}

func TestConvertToCPS(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(t0)
	a.Contribute(money.NGN(10000), t0)

	// No formal remittances yet: conversion not due.
	if _, _, err := a.ConvertToCPS(t0.AddDate(0, 6, 0)); !errors.Is(err, ErrConversionNotDue) {
		t.Fatalf("expected not-due, got %v", err)
	}
	if a.DueForCPSConversion(t0.AddDate(0, 6, 0)) {
		t.Fatal("must not be due without formal remittances")
	}

	// First formal-sector remittance starts the 1-month clock.
	remit := t0.AddDate(0, 2, 0)
	a.RecordFormalRemittance(remit)
	a.RecordFormalRemittance(remit.AddDate(0, 0, 10)) // repeat call must not move the clock
	if !a.FormalRemittanceSince.Equal(remit) {
		t.Fatal("formal remittance anchor moved")
	}
	if _, _, err := a.ConvertToCPS(remit.AddDate(0, 0, 29)); !errors.Is(err, ErrConversionNotDue) {
		t.Fatalf("expected not-due before 1 month, got %v", err)
	}

	// Exactly 1 month of formal remittances: convert.
	at := remit.AddDate(0, 1, 0)
	conv, converted, err := a.ConvertToCPS(at)
	if err != nil || !converted {
		t.Fatalf("conversion: %v %v", converted, err)
	}
	if conv.Contingent != money.NGN(5000) || conv.Retirement != money.NGN(5000) || !conv.ConvertedAt.Equal(at) {
		t.Fatalf("conversion payload: %+v", conv)
	}
	if a.Contingent != 0 || a.Retirement != 0 || !a.ConvertedToCPS {
		t.Fatalf("post-conversion state: %+v", a)
	}

	// Idempotent: repeat calls are no-ops, not errors.
	conv2, converted2, err := a.ConvertToCPS(at.AddDate(1, 0, 0))
	if err != nil || converted2 || conv2 != (CPSConversion{}) {
		t.Fatalf("repeat conversion must be an idempotent no-op: %+v %v %v", conv2, converted2, err)
	}

	// Late remittance records and contributions are rejected/no-op.
	a.RecordFormalRemittance(at.AddDate(0, 1, 0))
	if err := a.ContributeSupplementary(money.NGN(100), at, SourceFormalDirect, false); !errors.Is(err, ErrConverted) {
		t.Fatalf("expected converted error, got %v", err)
	}
}

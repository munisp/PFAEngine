package vc_test

// Cross-engine consistency: the Sep-2025 PPP Guidelines deem ALL
// Voluntary Contributions part of the Personal Pension Plan, so a member
// holding both VC and PPP money must get the SAME answers from
// internal/vc and internal/micropension.

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/vc"
)

// The PPP-deemed portion of a VC account must be kobo-for-kobo identical
// to a PPP account receiving the same (post-cutover) contributions:
// same 50/50 split, same seasoning anchor, same accessible amounts.
func TestVCDeemedMoneyMatchesPPPEngine(t *testing.T) {
	opened := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	lodgments := []struct {
		amount money.Kobo
		at     time.Time
	}{
		{money.NGN(10000), opened},
		{money.Kobo(101), opened.AddDate(0, 1, 0)}, // odd kobo: remainder to retirement/fixed
		{money.NGN(3333), opened.AddDate(0, 2, 0)},
	}

	v := vc.NewAccount(opened)
	p := micropension.Open(opened)
	for _, l := range lodgments {
		v.Contribute(l.amount, l.at)
		p.Contribute(l.amount, l.at)
	}

	// Identical kobo math in both engines.
	d := v.DeemedBalances()
	if d.LegacyContingent != 0 || d.LegacyFixed != 0 {
		t.Fatalf("post-cutover lodgments must be fully PPP-deemed: %+v", d)
	}
	if d.PPPContingent != p.Contingent {
		t.Fatalf("contingent mismatch: vc %s vs ppp %s", d.PPPContingent.Naira(), p.Contingent.Naira())
	}
	if d.PPPRetirement != p.Retirement {
		t.Fatalf("retirement mismatch: vc %s vs ppp %s", d.PPPRetirement.Naira(), p.Retirement.Naira())
	}

	// Same seasoning anchor: 3 months after ACCOUNT OPENING in both
	// engines — a withdrawal of the full contingent succeeds at the same
	// instant.
	at := opened.AddDate(0, micropension.SeasoningMonths, 0)
	if err := v.WithdrawContingent(d.PPPContingent, at); err != nil {
		t.Fatalf("vc deemed withdrawal at 3 months: %v", err)
	}
	if err := p.WithdrawContingent(p.Contingent, at); err != nil {
		t.Fatalf("ppp withdrawal at 3 months: %v", err)
	}
	if v.Contingent != 0 || p.Contingent != 0 {
		t.Fatalf("both engines must drain identically: vc %+v ppp %+v", v.Contingent, p.Contingent)
	}
}

// A member with grandfathered VC AND new PPP money: the legacy VC rights
// (1-year lock) are preserved while the PPP money follows the 3-month
// seasoning — the two regimes coexist on one member.
func TestMemberWithLegacyVCAndPPP(t *testing.T) {
	opened := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)

	v := vc.NewAccount(opened)
	v.Contribute(money.NGN(20000), opened) // legacy (pre-2025-09-01): locked 1 year

	p := micropension.Open(opened)
	p.Contribute(money.NGN(20000), opened.AddDate(0, 1, 0)) // PPP money

	at := opened.AddDate(0, 4, 0) // 4 months after opening
	// PPP side: seasoned, withdrawable.
	if err := p.WithdrawContingent(money.NGN(10000), at); err != nil {
		t.Fatalf("ppp withdrawal: %v", err)
	}
	// VC side: legacy lock still holds the grandfathered money.
	if err := v.WithdrawContingent(money.NGN(10000), at); err == nil {
		t.Fatal("legacy VC must stay locked until 1 year")
	}
	// At 1 year the legacy contingent unlocks.
	if err := v.WithdrawContingent(money.NGN(10000), opened.AddDate(1, 0, 0)); err != nil {
		t.Fatalf("grandfathered withdrawal: %v", err)
	}

	// Total contingent withdrawn across both engines is deterministic.
	if v.Contingent != 0 || p.Contingent != 0 {
		t.Fatalf("final balances: vc %s ppp %s", v.Contingent.Naira(), p.Contingent.Naira())
	}
}

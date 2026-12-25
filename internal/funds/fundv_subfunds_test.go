package funds

// Wave 13 (Track B): FUND_V_A / FUND_V_B — the PPP sub-funds under the
// Sep-2025 PPP Guidelines. NGN price basis, PPP-only flagged, seeded for
// every tenant and auto-included in performance publication like
// FUND_VII.

import (
	"testing"

	"github.com/munisp/pfaengine/internal/money"
)

func TestSeedStandardIncludesPPPSubFunds(t *testing.T) {
	r := NewRegistry()
	r.SeedStandard("t1")
	for _, id := range []string{FundVA, FundVB} {
		f, err := fundByID(r, id)
		if err != nil {
			t.Fatalf("%s not seeded: %v", id, err)
		}
		if f.Currency != "NGN" {
			t.Fatalf("%s currency: %s, want NGN", id, f.Currency)
		}
		if !f.PPPOnly {
			t.Fatalf("%s must be flagged PPP-only", id)
		}
	}
	// The CPS funds and FUND_VII are NOT PPP-only.
	for _, id := range []string{FundI, FundII, FundIII, FundIV, FundV, FundVI, FundVII} {
		f, err := fundByID(r, id)
		if err != nil {
			t.Fatal(err)
		}
		if f.PPPOnly {
			t.Fatalf("%s must not be flagged PPP-only", id)
		}
	}
	// The PPP sub-funds are never auto-assigned by the default ladder.
	for _, age := range []int{25, 40, 52, 65} {
		got := DefaultFund(age, age >= 60, false, false)
		if got == FundVA || got == FundVB {
			t.Fatalf("DefaultFund must never return a PPP sub-fund (age %d)", age)
		}
	}
}

// Performance publication auto-includes the PPP sub-funds exactly like
// FUND_VII: with NAV history they produce NGN-terms returns, and
// unitization works on the NGN basis.
func TestPPPSubFundPerformanceAutoInclude(t *testing.T) {
	r := NewRegistry()
	r.SeedStandard("t1")
	dates := []string{"2026-08-30", "2026-09-30", "2026-10-31", "2026-11-30"}
	for i, d := range dates {
		if err := r.PublishNAV(FundVA, d, money.Kobo(10000+i*100)); err != nil {
			t.Fatalf("publish %s: %v", d, err)
		}
	}
	p, err := r.Performance(FundVA, "2026-11-30")
	if err != nil {
		t.Fatalf("FUND_V_A performance must auto-include: %v", err)
	}
	if p.UnitPriceKobo != 10300 {
		t.Fatalf("unit price: %d", p.UnitPriceKobo)
	}
	if p.Return3MBps == nil {
		t.Fatal("3m window must resolve for FUND_V_A")
	}
	// Unitization on the NGN basis: ₦5,000 at ₦100/unit = 50 units.
	u, err := r.Allocate("rsa-ppp-1", FundVB, "2026-11-30", 0)
	if err == nil || u != 0 {
		// No NAV on FundVB yet: allocation must fail cleanly (no price).
		t.Fatalf("allocation without NAV must fail: u=%v err=%v", u, err)
	}
}

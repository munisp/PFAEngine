package funds

import (
	"testing"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// G11: SeedStandard registers all nine funds, with FUND_VII on a USD
// price basis (FCY Guidelines, Sep 2025) and FUND_V_A/FUND_V_B as the
// PPP sub-funds (Sep-2025 PPP Guidelines, Wave 13 Track B).
func TestSeedStandardIncludesFundVII(t *testing.T) {
	r := NewRegistry()
	r.SeedStandard("t1")
	ids := r.FundIDs()
	if len(ids) != 9 {
		t.Fatalf("expected 9 funds, got %v", ids)
	}
	f, err := fundByID(r, FundVII)
	if err != nil {
		t.Fatal(err)
	}
	if f.Currency != "USD" {
		t.Fatalf("FUND_VII currency: %s", f.Currency)
	}
	for _, id := range []string{FundI, FundII, FundIII, FundIV, FundV, FundVI} {
		g, err := fundByID(r, id)
		if err != nil || g.Currency != "NGN" {
			t.Fatalf("%s: %+v err=%v", id, g, err)
		}
	}
	// Fund VII is never auto-assigned by the default ladder.
	for _, age := range []int{25, 40, 52, 65} {
		if got := DefaultFund(age, age >= 60, false, false); got == FundVII {
			t.Fatalf("DefaultFund must never return FUND_VII (age %d)", age)
		}
	}
	if got := DefaultFund(30, false, true, true); got == FundVII {
		t.Fatal("sharia/aggressive opt-ins must never map to FUND_VII")
	}
}

func fundByID(r *Registry, id string) (Fund, error) {
	for _, fid := range r.FundIDs() {
		if fid == id {
			r.mu.Lock()
			f := *r.funds[id]
			r.mu.Unlock()
			return f, nil
		}
	}
	return Fund{}, ErrNoPrice
}

// G11: with no NAV published, FUND_VII's series is EMPTY (not an error),
// and Performance fails cleanly — the publication endpoint skips funds
// without a NAV, so the fund simply does not appear in
// /v1/funds/performance until its first USD NAV exists.
func TestFundVIINoNAVEmptyNotError(t *testing.T) {
	r := NewRegistry()
	r.SeedStandard("t1")
	series, err := r.Series(FundVII)
	if err != nil {
		t.Fatalf("Series must not error for a registered fund: %v", err)
	}
	if len(series) != 0 {
		t.Fatalf("expected empty series, got %+v", series)
	}
	if _, err := r.Performance(FundVII, "2026-12-01"); err == nil {
		t.Fatal("Performance with no NAV must fail cleanly (endpoint skips it)")
	}
	if _, _, ok := r.LatestPrice(FundVII, ""); ok {
		t.Fatal("LatestPrice must report no price before the first NAV")
	}
}

// G11: FUND_VII's performance series is computed in USD terms — prices
// are integer USD cents per unit, and the published returns are pure
// USD-terms returns (no conversion anywhere).
func TestFundVIIPerformanceUSD(t *testing.T) {
	r := NewRegistry()
	r.SeedStandard("t1")
	// $100.00/unit opening, +10% over a year, monthly fixes.
	dates := []string{
		"2025-11-30", "2025-12-31", "2026-01-31", "2026-02-28", "2026-03-31",
		"2026-04-30", "2026-05-31", "2026-06-30", "2026-07-31", "2026-08-31",
		"2026-09-30", "2026-10-31", "2026-11-30",
	}
	for i, d := range dates {
		// Linear ramp 10000 -> 11000 cents.
		price := money.Kobo(10000 + i*1000/(len(dates)-1))
		if err := r.PublishNAV(FundVII, d, price); err != nil {
			t.Fatalf("publish %s: %v", d, err)
		}
	}
	p, err := r.Performance(FundVII, "2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	if p.UnitPriceKobo != 11000 {
		t.Fatalf("unit price (USD cents): %d", p.UnitPriceKobo)
	}
	if p.Return12MBps == nil || *p.Return12MBps != 1000 {
		t.Fatalf("12m USD return: %+v", p.Return12MBps)
	}
	if p.Return3MBps == nil {
		t.Fatal("3m window must resolve")
	}
	// Unitization works on the USD basis: $5,000 at $100/unit = 50 units.
	u, err := r.Allocate("rsa-usd-1", FundVII, "2025-11-30", 500_000)
	if err != nil {
		t.Fatal(err)
	}
	if u != money.Unit(50*money.UnitScale) {
		t.Fatalf("units: %v", u)
	}
}

// G11: FUND_VII survives the snapshot round-trip with its USD currency.
func TestFundVIIRestore(t *testing.T) {
	r := NewRegistry()
	r.SeedStandard("t1")
	r.PublishNAV(FundVII, "2026-11-30", 11000)

	snaps := []persist.Snapshot{
		{Kind: "funds.fund", TenantID: "t1", EntityID: FundVII,
			Payload: []byte(`{"id":"FUND_VII","tenant_id":"t1","name":"Fund VII (Foreign Currency, USD)","currency":"USD"}`)},
		{Kind: "funds.nav", TenantID: "t1", EntityID: FundVII + "|2026-11-30",
			Payload: []byte(`{"fund_id":"FUND_VII","date":"2026-11-30","price_kobo":11000}`)},
	}
	r2 := NewRegistry()
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	f, err := fundByID(r2, FundVII)
	if err != nil || f.Currency != "USD" {
		t.Fatalf("restored fund: %+v err=%v", f, err)
	}
	p, err := r2.Price(FundVII, "2026-11-30")
	if err != nil || p != 11000 {
		t.Fatalf("restored price: %v err=%v", p, err)
	}
}

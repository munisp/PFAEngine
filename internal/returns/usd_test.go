package returns

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// G11: the USD fund (FUND_VII) is valued and returned in USD terms —
// integer USD cents, no currency conversion anywhere.
func TestUSDValuationAndReturns(t *testing.T) {
	day := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	vr, err := DailyValuationCcy("t1", "FUND_VII", "USD", day, 110_000_000, 11_000, money.Unit(10_000)*money.Unit(money.UnitScale))
	if err != nil {
		t.Fatal(err)
	}
	if vr.Currency != "USD" || vr.NAV != 110_000_000 || vr.UnitPrice != 11_000 {
		t.Fatalf("usd valuation: %+v", vr)
	}
	// Legacy constructor leaves Currency empty (NGN default).
	vrNGN, err := DailyValuation("t1", "FUND_II", day, 100, 100, 0)
	if err != nil || vrNGN.Currency != "" {
		t.Fatalf("ngn valuation: %+v err=%v", vrNGN, err)
	}
	if _, err := DailyValuationCcy("t1", "FUND_VII", "USD", day, -1, 0, 0); err != ErrNegativeValue {
		t.Fatalf("negative NAV: %v", err)
	}

	// A USD-cent unit-price series ($100.00 -> $110.00 over a year of
	// monthly fixes) yields the USD-terms return: +1000 bps period,
	// annualized 365/13 on the observation count.
	prices := make([]money.Kobo, 13)
	for i := range prices {
		prices[i] = money.Kobo(10_000 + i*1_000/12)
	}
	prices[12] = 11_000
	got := RollingReturn(prices)
	if want := int64(1000 * 365 / 13); got != want {
		t.Fatalf("usd rolling return: got %d want %d", got, want)
	}
	// TWR over the same USD sub-periods compounds in USD terms too.
	if twr := TWR([]int64{500, 476}); twr <= 0 {
		t.Fatalf("usd twr: %d", twr)
	}
}

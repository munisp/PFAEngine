package annuity

// Wave 13 Track F: quote-register validation, comparison ranking math
// (exact MulKobo expectations), sex/age-band matching, withdrawn /
// effective-window filtering, spread, and the PW breakeven helper.

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func quoteInput() RegisterQuoteInput {
	return RegisterQuoteInput{
		InsurerName: "Leadway Assurance", InsurerLicence: "NAICOM-012",
		ProductName: "Life Annuity Plus", MinAge: 50, MaxAge: 65,
		Sex: SexAny, GuaranteeYears: 10,
		MonthlyPerMillion: money.Kobo(6500), // ₦6,500/mo per ₦1m purchase
		EffectiveFrom:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func TestRegisterQuoteValidation(t *testing.T) {
	e := NewEngine()
	now := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		mut  func(*RegisterQuoteInput)
		want error
	}{
		{"empty licence", func(in *RegisterQuoteInput) { in.InsurerLicence = "" }, ErrLicenceRequired},
		{"empty insurer", func(in *RegisterQuoteInput) { in.InsurerName = "" }, ErrLicenceRequired},
		{"min age zero", func(in *RegisterQuoteInput) { in.MinAge = 0 }, ErrBadAgeBand},
		{"max below min", func(in *RegisterQuoteInput) { in.MinAge, in.MaxAge = 60, 50 }, ErrBadAgeBand},
		{"bad sex", func(in *RegisterQuoteInput) { in.Sex = "X" }, ErrBadSex},
		{"zero income", func(in *RegisterQuoteInput) { in.MonthlyPerMillion = 0 }, ErrIncomeNonPositive},
		{"negative income", func(in *RegisterQuoteInput) { in.MonthlyPerMillion = -5 }, ErrIncomeNonPositive},
		{"zero effective_from", func(in *RegisterQuoteInput) { in.EffectiveFrom = time.Time{} }, ErrBadEffectiveWindow},
		{"effective_to before from", func(in *RegisterQuoteInput) {
			to := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
			in.EffectiveTo = &to
		}, ErrBadEffectiveWindow},
	}
	for _, tc := range cases {
		in := quoteInput()
		tc.mut(&in)
		if _, err := e.RegisterQuote("t1", in, now); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	q, err := e.RegisterQuote("t1", quoteInput(), now)
	if err != nil {
		t.Fatal(err)
	}
	if q.ID != "aq-1" || q.Status != QuoteActive {
		t.Fatalf("quote = %+v", q)
	}

	// Withdraw is terminal and idempotent; unknown id fails.
	w, err := e.WithdrawQuote("t1", q.ID)
	if err != nil || w.Status != QuoteWithdrawn {
		t.Fatalf("withdraw = %+v, %v", w, err)
	}
	w2, err := e.WithdrawQuote("t1", q.ID)
	if err != nil || w2.Status != QuoteWithdrawn {
		t.Fatalf("re-withdraw = %+v, %v", w2, err)
	}
	if _, err := e.WithdrawQuote("t1", "aq-99"); !errors.Is(err, ErrQuoteNotFound) {
		t.Fatalf("withdraw unknown: %v", err)
	}
}

// seedComparison registers five quotes exercising every filter rule and
// returns the engine. At day 2026-06-15 only three of them match a
// 60-year-old male: aq-1 (ANY sex, rate 6500), aq-3 (M, rate 7000),
// aq-5 (ANY, rate 6500 — the tie with aq-1, broken by id).
func seedComparison(t *testing.T, now time.Time) *Engine {
	t.Helper()
	e := NewEngine()
	mk := func(mut func(*RegisterQuoteInput)) AnnuityQuote {
		in := quoteInput()
		mut(&in)
		q, err := e.RegisterQuote("t1", in, now)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	mk(func(in *RegisterQuoteInput) {})                                                // aq-1 match
	mk(func(in *RegisterQuoteInput) { in.Sex = SexFemale })                            // aq-2 wrong sex
	mk(func(in *RegisterQuoteInput) { in.Sex = SexMale; in.MonthlyPerMillion = 7000 }) // aq-3 match, best
	mk(func(in *RegisterQuoteInput) { in.MinAge, in.MaxAge = 66, 80 })                 // aq-4 age out of band
	mk(func(in *RegisterQuoteInput) {})                                                // aq-5 match (tie with aq-1)
	return e
}

func TestCompareRankingAndFilters(t *testing.T) {
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	e := seedComparison(t, time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	purchase := money.NGN(1_000_000) // ₦1m = 100_000_000 kobo

	c, err := e.Compare("t1", "m-1", purchase, 60, SexMale, now)
	if err != nil {
		t.Fatal(err)
	}
	// Illustrative-only is hard-set; the disclaimer is mandatory copy.
	if !c.IllustrativeOnly || c.Disclaimer != ComparisonDisclaimer {
		t.Fatalf("illustrative = %v, disclaimer = %q", c.IllustrativeOnly, c.Disclaimer)
	}
	if len(c.Quotes) != 3 {
		t.Fatalf("matched %d quotes, want 3: %+v", len(c.Quotes), c.Quotes)
	}
	// Order: aq-3 (7000) > aq-1 (6500) > aq-5 (6500 tie, id breaks).
	wantIDs := []string{"aq-3", "aq-1", "aq-5"}
	wantIncome := []money.Kobo{700_000, 650_000, 650_000} // MulKobo(100_000_000, rate, 1_000_000)
	wantSpread := []money.Kobo{0, 50_000, 50_000}
	for i, est := range c.Quotes {
		if est.Quote.ID != wantIDs[i] || est.Rank != i+1 {
			t.Errorf("row %d: id = %s rank = %d, want %s/%d", i, est.Quote.ID, est.Rank, wantIDs[i], i+1)
		}
		if est.MonthlyIncome != wantIncome[i] {
			t.Errorf("row %d: income = %d, want %d", i, est.MonthlyIncome, wantIncome[i])
		}
		if est.SpreadVsBest != wantSpread[i] {
			t.Errorf("row %d: spread_vs_best = %d, want %d", i, est.SpreadVsBest, wantSpread[i])
		}
		// ₦1m at 1730 bps nominal yields ~₦14,400/mo — above every
		// quoted draw, so the pot never exhausts and the breakeven is
		// nil (PW beats the annuity at any horizon here).
		if est.BreakevenMonths != nil {
			t.Errorf("row %d: breakeven = %d, want nil (pot outlives the cap)", i, *est.BreakevenMonths)
		}
	}
	if c.BestMonthlyIncome != 700_000 || c.WorstMonthlyIncome != 650_000 || c.Spread != 50_000 {
		t.Fatalf("summary best/worst/spread = %d/%d/%d", c.BestMonthlyIncome, c.WorstMonthlyIncome, c.Spread)
	}

	// A female member sees aq-2 (F) instead of aq-3 (M); all three
	// matches rate 6500 so the order is the id tie-break.
	c2, err := e.Compare("t1", "m-1", purchase, 60, SexFemale, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(c2.Quotes) != 3 || c2.Quotes[0].Quote.ID != "aq-1" ||
		c2.Quotes[1].Quote.ID != "aq-2" || c2.Quotes[2].Quote.ID != "aq-5" {
		t.Fatalf("female comparison = %+v", c2.Quotes)
	}

	// A 70-year-old only matches the 66–80 band.
	c3, err := e.Compare("t1", "m-1", purchase, 70, SexMale, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(c3.Quotes) != 1 || c3.Quotes[0].Quote.ID != "aq-4" {
		t.Fatalf("age-70 comparison = %+v", c3.Quotes)
	}

	// Withdrawn quotes are never ranked; not-yet-effective and expired
	// quotes are never ranked.
	w, err := e.WithdrawQuote("t1", "aq-4")
	if err != nil || w.Status != QuoteWithdrawn {
		t.Fatal(err)
	}
	if c4, _ := e.Compare("t1", "m-1", purchase, 70, SexMale, now); len(c4.Quotes) != 0 {
		t.Fatalf("withdrawn quote still ranked: %+v", c4.Quotes)
	}
	in := quoteInput()
	in.MinAge, in.MaxAge = 50, 65
	in.EffectiveFrom = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC) // future
	if _, err := e.RegisterQuote("t1", in, now); err != nil {
		t.Fatal(err)
	}
	to := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) // already expired
	in.EffectiveFrom = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in.EffectiveTo = &to
	if _, err := e.RegisterQuote("t1", in, now); err != nil {
		t.Fatal(err)
	}
	c5, err := e.Compare("t1", "m-1", purchase, 60, SexMale, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(c5.Quotes) != 3 { // unchanged: future + expired quotes filtered
		t.Fatalf("effective-window filter broken: %+v", c5.Quotes)
	}

	// Bad inputs.
	if _, err := e.Compare("t1", "m-1", 0, 60, SexMale, now); !errors.Is(err, ErrPurchaseNonPositive) {
		t.Fatalf("zero purchase: %v", err)
	}
	if _, err := e.Compare("t1", "m-1", purchase, 0, SexMale, now); !errors.Is(err, ErrBadMemberAge) {
		t.Fatalf("zero age: %v", err)
	}
	if _, err := e.Compare("t1", "m-1", purchase, 60, SexAny, now); !errors.Is(err, ErrBadSex) {
		t.Fatalf("ANY sex request: %v", err)
	}
}

func TestCompareRoundingExact(t *testing.T) {
	e := NewEngine()
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	in := quoteInput()
	in.MonthlyPerMillion = 5005
	if _, err := e.RegisterQuote("t1", in, now); err != nil {
		t.Fatal(err)
	}
	// purchase 100 kobo × 5005 / 1_000_000 = 0.5005 → rounds half away
	// from zero to 1 kobo (money.MulKobo semantics).
	c, err := e.Compare("t1", "m-1", 100, 60, SexMale, now)
	if err != nil {
		t.Fatal(err)
	}
	if c.Quotes[0].MonthlyIncome != 1 {
		t.Fatalf("income = %d, want 1 (round half up)", c.Quotes[0].MonthlyIncome)
	}
}

func TestPWExhaustionMonths(t *testing.T) {
	// Zero return: the pot lasts ceil(pot/draw) months exactly
	// (1000/300 → 700, 400, 100, gone in month 4).
	if m, exhausted := PWExhaustionMonths(1000, 300, 0); !exhausted || m != 4 {
		t.Fatalf("zero-return = %d/%v, want 4/true", m, exhausted)
	}
	// Draw at or below the monthly yield never exhausts within the cap:
	// 12,000 bps annual = 1,000 bps (10%) monthly; a ₦1 pot yields more
	// than a 1-kobo draw.
	if _, exhausted := PWExhaustionMonths(100_000, 1, 12000); exhausted {
		t.Fatal("yield-covered draw must not exhaust")
	}
	// Empty pot exhausts immediately; zero draw never exhausts.
	if m, exhausted := PWExhaustionMonths(0, 300, 0); !exhausted || m != 0 {
		t.Fatalf("empty pot = %d/%v", m, exhausted)
	}
	if _, exhausted := PWExhaustionMonths(1000, 0, 0); exhausted {
		t.Fatal("zero draw must not exhaust")
	}
	// Deterministic: same inputs → same output.
	a, _ := PWExhaustionMonths(100_000_000, 650_000, BreakevenReturnBps())
	b, _ := PWExhaustionMonths(100_000_000, 650_000, BreakevenReturnBps())
	if a != b {
		t.Fatalf("non-deterministic: %d vs %d", a, b)
	}
	// ₦1m at ₦6,500/mo under the documented nominal return (1730 bps)
	// yields ~₦14,400/mo — the draw is below the yield, so the pot
	// outlives the cap.
	if _, exhausted := PWExhaustionMonths(100_000_000, 650_000, BreakevenReturnBps()); exhausted {
		t.Fatal("draw below monthly yield must not exhaust")
	}
	// A draw ABOVE the yield exhausts in a plausible horizon: ₦2m/mo
	// on a ₦1m pot at 1730 bps must last years, not months/centuries.
	m, exhausted := PWExhaustionMonths(100_000_000, 2_000_000, BreakevenReturnBps())
	if !exhausted || m < 24 || m > 1200 {
		t.Fatalf("high draw = %d months exhausted=%v, want exhausted within (24, 1200)", m, exhausted)
	}
}

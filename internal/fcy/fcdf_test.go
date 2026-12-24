package fcy

import "testing"

func TestFCDFGlobalLimit(t *testing.T) {
	// Global fund $1,000,000 (100_000_000 cents): the 20% FCDF cap is
	// $200,000 (20_000_000 cents).
	global := Cents(100_000_000)
	if v := ValidateFCDF(global, 20_000_000, nil); len(v) != 0 {
		t.Fatalf("at the cap must be compliant: %+v", v)
	}
	v := ValidateFCDF(global, 20_000_001, nil)
	if len(v) != 1 || v[0].Rule != "GLOBAL_LIMIT" {
		t.Fatalf("above the cap: %+v", v)
	}
	// No global fund value with any invested amount violates the limit.
	if v := ValidateFCDF(0, 1, nil); len(v) != 1 || v[0].Rule != "GLOBAL_LIMIT" {
		t.Fatalf("zero fund: %+v", v)
	}
}

func TestFCDFRatingFloor(t *testing.T) {
	global := Cents(1_000_000_000)
	compliant := []FCDFHolding{
		{Ref: "bond-aaa", AmountCents: 1000, Rating: "AAA", Currency: "USD"},
		{Ref: "bond-bbb-", AmountCents: 1000, Rating: "BBB-", Currency: "USD"},
		{Ref: "bond-a", AmountCents: 1000, Rating: "A", Currency: "USD"},
	}
	if v := ValidateFCDF(global, 3000, compliant); len(v) != 0 {
		t.Fatalf("investment grade must pass: %+v", v)
	}
	bad := []FCDFHolding{
		{Ref: "junk-bb", AmountCents: 1000, Rating: "BB", Currency: "USD"},
		{Ref: "junk-b", AmountCents: 1000, Rating: "B+", Currency: "USD"},
		{Ref: "unrated", AmountCents: 1000, Rating: "", Currency: "USD"},
	}
	v := ValidateFCDF(global, 3000, bad)
	if len(v) != 3 {
		t.Fatalf("sub-floor holdings: %+v", v)
	}
	for _, viol := range v {
		if viol.Rule != "RATING_FLOOR" {
			t.Fatalf("wrong rule: %+v", viol)
		}
	}
}

func TestFCDFHedgingGate(t *testing.T) {
	global := Cents(1_000_000_000)
	// Naira holding without a hedge: violation.
	v := ValidateFCDF(global, 1000, []FCDFHolding{
		{Ref: "ngn-bond", AmountCents: 1000, Rating: "A", Currency: "NGN"},
	})
	if len(v) != 1 || v[0].Rule != "HEDGING_GATE" || v[0].Ref != "ngn-bond" {
		t.Fatalf("unhedged naira: %+v", v)
	}
	// Hedged naira holding: compliant.
	if v := ValidateFCDF(global, 1000, []FCDFHolding{
		{Ref: "ngn-bond", AmountCents: 1000, Rating: "A", Currency: "NGN", Hedged: true},
	}); len(v) != 0 {
		t.Fatalf("hedged naira must pass: %+v", v)
	}
	// USD holding: the gate does not apply.
	if v := ValidateFCDF(global, 1000, []FCDFHolding{
		{Ref: "us-t", AmountCents: 1000, Rating: "AAA", Currency: "USD"},
	}); len(v) != 0 {
		t.Fatalf("usd holding: %+v", v)
	}
}

func TestFCDFCombinedViolations(t *testing.T) {
	// Over-limit book + sub-floor rating + unhedged naira: all three fire.
	v := ValidateFCDF(100_000_000, 30_000_000, []FCDFHolding{
		{Ref: "h1", AmountCents: 30_000_000, Rating: "BB", Currency: "NGN"},
	})
	rules := map[string]bool{}
	for _, viol := range v {
		rules[viol.Rule] = true
	}
	if len(v) != 3 || !rules["GLOBAL_LIMIT"] || !rules["RATING_FLOOR"] || !rules["HEDGING_GATE"] {
		t.Fatalf("combined: %+v", v)
	}
}

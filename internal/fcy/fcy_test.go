package fcy

import (
	"errors"
	"testing"
	"time"
)

func TestContributeSplit(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(10000, opened) // $100 -> 6000 contingent / 4000 retirement
	if a.Contingent != 6000 || a.Retirement != 4000 {
		t.Fatalf("split: %+v", a)
	}
	a.Contribute(101, opened) // 60 contingent, 41 retirement (remainder to retirement)
	if a.Contingent != 6060 || a.Retirement != 4041 {
		t.Fatalf("odd split: %+v", a)
	}
	if a.FirstContributionAt != opened {
		t.Fatalf("first contribution anchor: %v", a.FirstContributionAt)
	}
}

func TestWithdrawSeasoning(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(100000, opened)
	if _, err := a.Withdraw(1000, opened.AddDate(0, 5, 29), 0); !errors.Is(err, ErrSeasoning) {
		t.Fatalf("expected seasoning, got %v", err)
	}
	// Exactly 6 months: allowed.
	if _, err := a.Withdraw(1000, opened.AddDate(0, 6, 0), 0); err != nil {
		t.Fatalf("6-month withdrawal: %v", err)
	}
	if a.Contingent != 59000 {
		t.Fatalf("balance %d", a.Contingent)
	}
}

func TestWithdrawYearlyCap(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(1000000, opened)
	m := opened.AddDate(0, 7, 0)
	if _, err := a.Withdraw(1000, m, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Withdraw(1000, m.AddDate(0, 1, 0), 0); err != nil {
		t.Fatal(err)
	}
	// Third within the same rolling year: blocked.
	if _, err := a.Withdraw(1000, m.AddDate(0, 2, 0), 0); !errors.Is(err, ErrWithdrawalCap) {
		t.Fatalf("expected cap, got %v", err)
	}
	// Rolling year elapses (YearStart was the first withdrawal): allowed again.
	if _, err := a.Withdraw(1000, m.AddDate(1, 0, 0), 0); err != nil {
		t.Fatalf("new rolling year: %v", err)
	}
	// Contingent-only: cannot exceed contingent balance.
	if _, err := a.Withdraw(a.Contingent+1, m.AddDate(1, 0, 1), 0); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("expected insufficient, got %v", err)
	}
	if a.Retirement != 400000 {
		t.Fatal("retirement balance changed")
	}
}

func TestWithdrawSeasoningAppliesToEveryWithdrawal(t *testing.T) {
	// PenCom Sep-2025: the 6-month minimum holding period gates ANY
	// withdrawal, not just the first.
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(100000, opened)
	a.Contribute(100000, opened.AddDate(0, 2, 0)) // later contribution still gated by opening
	if _, err := a.Withdraw(1000, opened.AddDate(0, 4, 0), 0); !errors.Is(err, ErrSeasoning) {
		t.Fatalf("expected seasoning, got %v", err)
	}
	if a.TotalWithdrawals != 0 {
		t.Fatal("rejected withdrawal mutated counters")
	}
}

func TestRetirementNotice(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(1000000, opened) // 400000 retirement
	at := opened.AddDate(0, 7, 0)

	// No notice recorded: rejected.
	if _, err := a.WithdrawRetirement(1000, at, 0); !errors.Is(err, ErrRetirementNotice) {
		t.Fatalf("expected notice error, got %v", err)
	}
	a.RecordRetirementNotice(at)
	if got := a.RetirementNoticeMaturesAt(); !got.Equal(at.AddDate(0, 1, 0)) {
		t.Fatalf("maturity: %v", got)
	}
	// Notice not yet matured: rejected (422 at the HTTP layer).
	if _, err := a.WithdrawRetirement(1000, at.AddDate(0, 0, 20), 0); !errors.Is(err, ErrNoticeImmature) {
		t.Fatalf("expected immature notice, got %v", err)
	}
	// Matured: pays out of retirement and consumes the notice.
	if _, err := a.WithdrawRetirement(1000, at.AddDate(0, 1, 0), 0); err != nil {
		t.Fatal(err)
	}
	if a.Retirement != 399000 {
		t.Fatalf("retirement balance %d", a.Retirement)
	}
	if a.RetirementNoticeSet {
		t.Fatal("notice must be consumed by the withdrawal")
	}
	// A second retirement withdrawal needs a new notice.
	if _, err := a.WithdrawRetirement(1000, at.AddDate(0, 2, 0), 0); !errors.Is(err, ErrRetirementNotice) {
		t.Fatalf("expected notice error after consumption, got %v", err)
	}
	// The rolling-year cap is shared across sub-balances: the retirement
	// withdrawal above counted as withdrawal #1 of the year.
	a.RecordRetirementNotice(at.AddDate(0, 2, 0))
	if _, err := a.WithdrawRetirement(1000, at.AddDate(0, 3, 0), 0); err != nil {
		t.Fatal(err) // #2
	}
	a.RecordRetirementNotice(at.AddDate(0, 3, 0))
	if _, err := a.WithdrawRetirement(1000, at.AddDate(0, 4, 0), 0); !errors.Is(err, ErrWithdrawalCap) {
		t.Fatalf("expected shared cap, got %v", err)
	}
	// Cannot exceed the retirement sub-balance.
	a2 := NewAccount(opened)
	a2.Contribute(10000, opened)
	a2.RecordRetirementNotice(opened.AddDate(0, 6, 0))
	if _, err := a2.WithdrawRetirement(4001, opened.AddDate(0, 7, 0), 0); !errors.Is(err, ErrInsufficientRet) {
		t.Fatalf("expected insufficient retirement, got %v", err)
	}
}

func TestEarlyWithdrawalTax(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(1000000, opened)

	// Within 5 years of the first contribution: 10% (100 permille) tax on
	// the withdrawal, with a 21-day remittance-due record.
	tr, err := a.Withdraw(10000, opened.AddDate(0, 7, 0), 100)
	if err != nil {
		t.Fatal(err)
	}
	if tr.TaxCents != 1000 || tr.BaseCents != 10000 || tr.RateMille != 100 {
		t.Fatalf("tax: %+v", tr)
	}
	if want := opened.AddDate(0, 7, TaxRemittanceDays); !tr.DueAt.Equal(want) {
		t.Fatalf("due_at %v, want %v", tr.DueAt, want)
	}
	if tr.ID != "tax-1" || tr.Remitted {
		t.Fatalf("remittance record: %+v", tr)
	}
	if a.TaxDueCents() != 1000 {
		t.Fatalf("tax due %d", a.TaxDueCents())
	}
	// After the 5-year window: no tax.
	tr, err = a.Withdraw(10000, opened.AddDate(5, 1, 0), 100)
	if err != nil {
		t.Fatal(err)
	}
	if tr.TaxCents != 0 {
		t.Fatalf("tax after window: %+v", tr)
	}
	// Non-positive rate disables the tax.
	a2 := NewAccount(opened)
	a2.Contribute(1000000, opened)
	tr, err = a2.Withdraw(10000, opened.AddDate(0, 7, 0), 0)
	if err != nil || tr.TaxCents != 0 {
		t.Fatalf("disabled rate: %+v %v", tr, err)
	}
}

func TestSourceBinding(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Bound account: matching source passes, a different source is rejected.
	a := NewAccount(opened)
	a.bindSource(Source{Type: SourceNRNOA, Ref: "GTB-123"})
	if err := a.checkSource(Source{Type: SourceNRNOA, Ref: "GTB-123"}); err != nil {
		t.Fatal(err)
	}
	if err := a.checkSource(Source{Type: SourceDomiciliary, Ref: "GTB-123"}); !errors.Is(err, ErrSourceMismatch) {
		t.Fatalf("mixed source type: %v", err)
	}
	if err := a.checkSource(Source{Type: SourceNRNOA, Ref: "GTB-999"}); !errors.Is(err, ErrSourceMismatch) {
		t.Fatalf("different source ref: %v", err)
	}
	// A bound account rejects source-less contributions.
	if err := a.checkSource(Source{}); !errors.Is(err, ErrSourceMismatch) {
		t.Fatalf("missing source on bound account: %v", err)
	}
	// Unbound account: first source binds; empty stays unbound.
	b := NewAccount(opened)
	if err := b.checkSource(Source{}); err != nil {
		t.Fatal(err)
	}
	b.bindSource(Source{})
	if b.SourceType != "" {
		t.Fatal("empty source must not bind")
	}
	b.bindSource(Source{Type: SourceDomiciliary, Ref: "ZB-77"})
	if b.SourceType != SourceDomiciliary || b.SourceRef != "ZB-77" {
		t.Fatalf("binding: %+v", b)
	}
	// Validation: only NRNOA/DOMICILIARY with a ref.
	if err := (Source{Type: "BANK", Ref: "x"}).Validate(); !errors.Is(err, ErrBadSource) {
		t.Fatalf("bad type: %v", err)
	}
	if err := (Source{Type: SourceNRNOA}).Validate(); !errors.Is(err, ErrBadSource) {
		t.Fatalf("missing ref: %v", err)
	}
	if err := (Source{Type: SourceNRNOA, Ref: "x"}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestNFIUReportable(t *testing.T) {
	cases := []struct {
		amount Cents
		want   bool
	}{
		{999_999, false},
		{1_000_000, false}, // exactly $10,000: not strictly greater
		{1_000_001, true},
		{50_000_000, true},
	}
	for _, tc := range cases {
		if got := NFIUReportable(tc.amount); got != tc.want {
			t.Fatalf("NFIUReportable(%d) = %v, want %v", tc.amount, got, tc.want)
		}
	}
}

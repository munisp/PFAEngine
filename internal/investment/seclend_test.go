package investment

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// (a) Policy tracker: 90-day submission window boundary + annual review.
func TestPolicySubmissionDeadlineBoundary(t *testing.T) {
	approved := time.Date(2025, 9, 15, 0, 0, 0, 0, time.UTC)
	p := NewPolicy("t1", approved)
	due := p.SubmissionDue()
	if !due.Equal(approved.AddDate(0, 0, 90)) {
		t.Fatalf("submission due %s, want approval+90d", due)
	}
	// Day 90 exactly: not overdue.
	if b := p.PolicyBreaches(due); len(b) != 0 {
		t.Fatalf("day-90 must not be overdue: %v", b)
	}
	// Day 91: overdue submission flag.
	b := p.PolicyBreaches(due.Add(24 * time.Hour))
	if len(b) != 1 || b[0].Rule != RulePolicySubmissionOverdue {
		t.Fatalf("day-91 must flag submission overdue: %v", b)
	}
	// On-time submission clears the flag.
	p.RecordSubmission(due.Add(-48 * time.Hour))
	if b := p.PolicyBreaches(due.Add(24 * time.Hour)); len(b) != 0 {
		t.Fatalf("on-time submission must clear the flag: %v", b)
	}
}

func TestPolicyLateSubmissionFlagged(t *testing.T) {
	approved := time.Date(2025, 9, 15, 0, 0, 0, 0, time.UTC)
	p := NewPolicy("t1", approved)
	p.RecordSubmission(approved.AddDate(0, 0, 91)) // submitted, but late
	b := p.PolicyBreaches(approved.AddDate(0, 0, 100))
	found := false
	for _, x := range b {
		if x.Rule == RulePolicySubmissionOverdue {
			found = true
		}
	}
	if !found {
		t.Fatalf("late submission must remain flagged: %v", b)
	}
}

func TestPolicyAnnualReview(t *testing.T) {
	approved := time.Date(2025, 9, 15, 0, 0, 0, 0, time.UTC)
	p := NewPolicy("t1", approved)
	p.RecordSubmission(approved.AddDate(0, 0, 30))
	// Review due exactly one year after approval.
	if !p.ReviewDue().Equal(approved.AddDate(1, 0, 0)) {
		t.Fatalf("review due %s", p.ReviewDue())
	}
	if b := p.PolicyBreaches(approved.AddDate(1, 0, 0)); len(b) != 0 {
		t.Fatalf("review not overdue on its due date: %v", b)
	}
	if b := p.PolicyBreaches(approved.AddDate(1, 0, 1)); len(b) != 1 || b[0].Rule != RulePolicyReviewOverdue {
		t.Fatalf("review overdue after a year: %v", b)
	}
	// A review resets the clock.
	reviewed := approved.AddDate(1, 0, 2)
	p.RecordReview(reviewed)
	if !p.ReviewDue().Equal(reviewed.AddDate(1, 0, 0)) {
		t.Fatalf("review due must track last review: %s", p.ReviewDue())
	}
	if b := p.PolicyBreaches(reviewed.AddDate(0, 6, 0)); len(b) != 0 {
		t.Fatalf("no breach after fresh review: %v", b)
	}
}

// (b) Repo eligibility: allowlist boundary.
func TestRepoEligibilityAllowlist(t *testing.T) {
	a := NewSecurityAllowlist("NGFGN2031", "NGTB364D")
	if err := ValidateRepo("NGFGN2031", a); err != nil {
		t.Fatalf("designated gov security must be eligible: %v", err)
	}
	if err := ValidateRepo("CORPBOND1", a); !errors.Is(err, ErrRepoIneligibleSecurity) {
		t.Fatalf("corporate bond must be rejected: %v", err)
	}
	if err := ValidateRepo("NGFGN2031", nil); !errors.Is(err, ErrRepoIneligibleSecurity) {
		t.Fatalf("nil allowlist must fail closed: %v", err)
	}
	a.Revoke("NGFGN2031")
	if err := ValidateRepo("NGFGN2031", a); !errors.Is(err, ErrRepoIneligibleSecurity) {
		t.Fatalf("revoked instrument must be rejected: %v", err)
	}
}

// (c) Reinvestment: maturity 90 ok / 91 rejected; WAM exactly 60 ok / 61 rejected.
func TestReinvestmentMaturityBoundary(t *testing.T) {
	// A 90-day instrument balanced by an overnight leg keeps WAM under 60.
	ok := []Reinvestment{
		{InstrumentID: "i1", Value: money.NGN(1000), MaturityDays: 90},
		{InstrumentID: "i0", Value: money.NGN(1000), MaturityDays: 0},
	}
	if err := ValidateReinvestment(ok); err != nil {
		t.Fatalf("90-day maturity must pass: %v", err)
	}
	bad := []Reinvestment{{InstrumentID: "i2", Value: money.NGN(1000), MaturityDays: 91}}
	if err := ValidateReinvestment(bad); !errors.Is(err, ErrReinvestmentMaturity) {
		t.Fatalf("91-day maturity must fail: %v", err)
	}
}

func TestReinvestmentWAMBoundary(t *testing.T) {
	// WAM exactly 60: two equal positions at 30 and 90 days.
	exact := []Reinvestment{
		{InstrumentID: "a", Value: money.NGN(1000), MaturityDays: 30},
		{InstrumentID: "b", Value: money.NGN(1000), MaturityDays: 90},
	}
	if w := WAMDays(exact); w != 60 {
		t.Fatalf("wam = %d, want exactly 60", w)
	}
	if err := ValidateReinvestment(exact); err != nil {
		t.Fatalf("wam 60 must pass: %v", err)
	}
	// WAM 61: weight the 90-day leg higher (2:1 -> 70; use 1:2 -> 50; need 61).
	over := []Reinvestment{
		{InstrumentID: "a", Value: money.NGN(390), MaturityDays: 60},
		{InstrumentID: "b", Value: money.NGN(610), MaturityDays: 61},
	}
	if w := WAMDays(over); w != 61 {
		t.Fatalf("wam = %d, want 61", w)
	}
	if err := ValidateReinvestment(over); !errors.Is(err, ErrReinvestmentWAM) {
		t.Fatalf("wam 61 must fail: %v", err)
	}
	// Ceiling rounding: a fractional WAM just above 60 must round UP to 61.
	frac := []Reinvestment{
		{InstrumentID: "a", Value: money.NGN(999), MaturityDays: 60},
		{InstrumentID: "b", Value: money.NGN(1), MaturityDays: 61},
	}
	if w := WAMDays(frac); w != 61 {
		t.Fatalf("fractional wam must round up to 61, got %d", w)
	}
	if err := ValidateReinvestment(frac); !errors.Is(err, ErrReinvestmentWAM) {
		t.Fatalf("fractional wam >60 must fail (no round-down into compliance): %v", err)
	}
}

// (d) PDMM registry.
func TestPDMMRegistry(t *testing.T) {
	r := NewPDMMRegistry("pdmm-1", "pdmm-2")
	if err := r.ValidateCounterparty("pdmm-1"); err != nil {
		t.Fatalf("registered PDMM must pass: %v", err)
	}
	if err := r.ValidateCounterparty("broker-x"); !errors.Is(err, ErrNonPDMMCounterparty) {
		t.Fatalf("non-PDMM must be rejected: %v", err)
	}
	r.Deregister("pdmm-1")
	if err := r.ValidateCounterparty("pdmm-1"); !errors.Is(err, ErrNonPDMMCounterparty) {
		t.Fatalf("deregistered PDMM must be rejected: %v", err)
	}
	var nilReg *PDMMRegistry
	if err := nilReg.ValidateCounterparty("pdmm-1"); !errors.Is(err, ErrNonPDMMCounterparty) {
		t.Fatalf("nil registry must fail closed: %v", err)
	}
}

// (d)+(e) MTM assessment and refund math.
func TestAssessMTMBreachRefundMath(t *testing.T) {
	at := time.Date(2025, 10, 1, 9, 0, 0, 0, time.UTC)
	c := MTMConfirmation{
		AgreementID: "repo-1", RSAID: "rsa-9", Counterparty: "pdmm-1",
		TradePrice: money.NGN(100000), MarketPrice: money.NGN(100500), // ₦500 differential
		TradeRateBps: 1900, MarketRateBps: 1950, // 50 bps deviation
		ConfirmedAt: at,
	}
	if c.PriceDifferential() != money.NGN(500) {
		t.Fatalf("differential = %s", c.PriceDifferential().Naira())
	}
	if c.RateDeviationBps() != 50 {
		t.Fatalf("rate deviation = %d", c.RateDeviationBps())
	}
	// Within tolerance: no breach.
	if _, breach := AssessMTM("t1", "x", c, 100, 100); breach {
		t.Fatal("within tolerance must not breach")
	}
	// Price tolerance 40 bps of mark = ₦402 → ₦500 diff breaches.
	ri, breach := AssessMTM("t1", "rfnd-000001", c, 40, 100)
	if !breach {
		t.Fatal("price differential beyond tolerance must breach")
	}
	// Refund = 300% of ₦500 = ₦1,500 exactly (integer kobo).
	if ri.Amount != money.NGN(1500) || ri.Differential != money.NGN(500) || ri.RefundPct != 300 {
		t.Fatalf("refund %+v, want ₦1,500 on ₦500 differential", ri)
	}
	if ri.RSAID != "rsa-9" || ri.AgreementID != "repo-1" {
		t.Fatalf("refund target wrong: %+v", ri)
	}
	// Pure rate breach with no price differential: breach, zero refund.
	c2 := c
	c2.TradePrice = c.MarketPrice
	ri2, breach2 := AssessMTM("t1", "rfnd-000002", c2, 40, 40)
	if !breach2 || ri2.Amount != 0 {
		t.Fatalf("rate-only breach must emit zero-amount instruction: %+v breach=%v", ri2, breach2)
	}
	// Market price below trade price: no negative differential, no refund.
	c3 := c
	c3.TradePrice, c3.MarketPrice = c.MarketPrice, c.TradePrice
	if _, breach3 := AssessMTM("t1", "x", c3, 40, 100); breach3 {
		t.Fatal("fund-favourable price must not breach")
	}
}

func TestMonitorRecordsAndRefunds(t *testing.T) {
	m := NewMonitor(40, 40)
	at := time.Date(2025, 10, 1, 9, 0, 0, 0, time.UTC)
	clean := MTMConfirmation{AgreementID: "r1", TradePrice: money.NGN(100), MarketPrice: money.NGN(100),
		TradeRateBps: 1900, MarketRateBps: 1900, ConfirmedAt: at}
	bad := MTMConfirmation{AgreementID: "r2", RSAID: "rsa-1", TradePrice: money.NGN(100000), MarketPrice: money.NGN(101000),
		TradeRateBps: 1900, MarketRateBps: 1900, ConfirmedAt: at}
	if _, breach := m.Record("t1", clean); breach {
		t.Fatal("clean confirmation must not breach")
	}
	ri, breach := m.Record("t1", bad)
	if !breach || ri.ID != "rfnd-000001" || ri.Amount != money.NGN(3000) {
		t.Fatalf("first breach must emit rfnd-000001 for ₦3,000: %+v", ri)
	}
	if got := m.Confirmations(); len(got) != 2 {
		t.Fatalf("confirmations recorded: %d", len(got))
	}
	if got := m.Refunds(); len(got) != 1 || got[0].ID != "rfnd-000001" {
		t.Fatalf("refunds: %+v", got)
	}
}

// TestMonitorConfirmationIDIdempotency covers the Wave-9 refund wiring:
// a daily job re-submission keyed by ConfirmationID replays the ORIGINAL
// outcome (deterministic "rfnd-<id>" instruction) and never double-emits.
func TestMonitorConfirmationIDIdempotency(t *testing.T) {
	m := NewMonitor(40, 40)
	at := time.Date(2025, 10, 1, 9, 0, 0, 0, time.UTC)
	breach := MTMConfirmation{ConfirmationID: "r2-2025-10-01", AgreementID: "r2", RSAID: "rsa-1",
		TradePrice: money.NGN(100000), MarketPrice: money.NGN(101000),
		TradeRateBps: 1900, MarketRateBps: 1900, ConfirmedAt: at}
	clean := MTMConfirmation{ConfirmationID: "r1-2025-10-01", AgreementID: "r1",
		TradePrice: money.NGN(100), MarketPrice: money.NGN(100),
		TradeRateBps: 1900, MarketRateBps: 1900, ConfirmedAt: at}

	ri1, breached1 := m.Record("t1", breach)
	if !breached1 || ri1.ID != "rfnd-r2-2025-10-01" || ri1.Amount != money.NGN(3000) {
		t.Fatalf("keyed breach must emit deterministic refund ID: %+v", ri1)
	}
	if _, b := m.Record("t1", clean); b {
		t.Fatal("clean keyed confirmation must not breach")
	}
	// Replay of both: identical outcomes, nothing appended.
	ri2, breached2 := m.Record("t1", breach)
	if !breached2 || ri2 != ri1 {
		t.Fatalf("breach replay must return the original instruction: %+v vs %+v", ri2, ri1)
	}
	if _, b := m.Record("t1", clean); b {
		t.Fatal("clean replay must stay clean")
	}
	if got := m.Confirmations(); len(got) != 2 {
		t.Fatalf("replays must not duplicate confirmations: %d", len(got))
	}
	if got := m.Refunds(); len(got) != 1 || got[0].ID != "rfnd-r2-2025-10-01" {
		t.Fatalf("replays must not duplicate refunds: %+v", got)
	}
	// Unkeyed confirmations keep the legacy sequential IDs.
	ri3, b3 := m.Record("t1", MTMConfirmation{AgreementID: "r3", RSAID: "rsa-9",
		TradePrice: money.NGN(100000), MarketPrice: money.NGN(101000),
		TradeRateBps: 1900, MarketRateBps: 1900, ConfirmedAt: at})
	if !b3 || ri3.ID != "rfnd-000002" {
		t.Fatalf("unkeyed breach must keep sequential IDs: %+v", ri3)
	}
}

package benefit

// Wave 13 (Track E, C4): 48-hour benefits-SLA report math — population
// (decided in period), the exactly-48h boundary (WITHIN), avg/p95,
// breaches, the decided→paid leg, env override, and snapshot decode.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

func claimAt(id string, submitted, decided time.Time) Claim {
	return Claim{
		ID: id, TenantID: "t1", RSAID: "rsa-" + id, Type: LumpSum,
		State: StateApproved, SubmittedAt: submitted, DecidedAt: decided,
	}
}

func TestSLAReportMath(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	claims := []Claim{
		// within: 24h
		claimAt("clm-1", base, base.Add(24*time.Hour)),
		// boundary: EXACTLY 48h is WITHIN (deadline, not breach trigger)
		claimAt("clm-2", base, base.Add(48*time.Hour)),
		// breach: 72h
		claimAt("clm-3", base, base.Add(72*time.Hour)),
		// undecided: excluded from the population
		{ID: "clm-4", TenantID: "t1", State: StateSubmitted, SubmittedAt: base},
		// decided in another period: excluded
		claimAt("clm-5", base.AddDate(0, 1, 0), base.AddDate(0, 1, 0).Add(time.Hour)),
	}
	rep, err := ComputeSLAReport(claims, "2026-11", 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClaimsDecided != 3 || rep.WithinSLA != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if len(rep.Breaches) != 1 || rep.Breaches[0].ClaimID != "clm-3" || rep.Breaches[0].Hours != 72 {
		t.Fatalf("breaches = %+v", rep.Breaches)
	}
	// pct = 2/3 = 66.67; avg = (24+48+72)/3 = 48; p95 (nearest-rank) = 72.
	if rep.Pct != 66.67 || rep.AvgHours != 48 || rep.P95Hours != 72 {
		t.Fatalf("math: pct=%v avg=%v p95=%v", rep.Pct, rep.AvgHours, rep.P95Hours)
	}
	if rep.SLAHours != 48 {
		t.Fatalf("sla_hours = %d", rep.SLAHours)
	}
}

func TestSLAReportPaidLeg(t *testing.T) {
	base := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	paid := claimAt("clm-1", base, base.Add(20*time.Hour))
	paid.PaidAt = base.Add(26 * time.Hour) // 6h decided -> paid
	rep, err := ComputeSLAReport([]Claim{paid, claimAt("clm-2", base, base.Add(10*time.Hour))}, "2026-11", 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PaidCount != 1 || rep.AvgPaidHours != 6 {
		t.Fatalf("paid leg = count %d avg %v", rep.PaidCount, rep.AvgPaidHours)
	}
}

func TestSLAReportEmptyAndBadPeriod(t *testing.T) {
	rep, err := ComputeSLAReport(nil, "2026-11", 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClaimsDecided != 0 || rep.Pct != 0 || rep.Breaches == nil {
		t.Fatalf("empty report = %+v", rep)
	}
	if _, err = ComputeSLAReport(nil, "2026-13", 48*time.Hour); err == nil {
		t.Fatal("bad period must fail")
	}
}

func TestSLAWindowEnv(t *testing.T) {
	t.Setenv("BENEFIT_SLA_HOURS", "")
	if SLAWindow() != 48*time.Hour {
		t.Fatalf("default = %v", SLAWindow())
	}
	t.Setenv("BENEFIT_SLA_HOURS", "24")
	if SLAWindow() != 24*time.Hour {
		t.Fatalf("override = %v", SLAWindow())
	}
	t.Setenv("BENEFIT_SLA_HOURS", "bogus")
	if SLAWindow() != 48*time.Hour {
		t.Fatalf("malformed override must fall back, got %v", SLAWindow())
	}
}

func TestClaimsFromSnapshots(t *testing.T) {
	c := claimAt("clm-1", time.Now().Add(-time.Hour), time.Now())
	payload, _ := json.Marshal(c)
	snaps := []persist.Snapshot{
		{Kind: kindClaim, TenantID: "t1", EntityID: c.ID, Payload: payload},
		{Kind: "docslib.form", TenantID: "t1", EntityID: "x", Payload: []byte(`{}`)},
	}
	claims, err := ClaimsFromSnapshots(snaps)
	if err != nil || len(claims) != 1 || claims[0].ID != "clm-1" {
		t.Fatalf("claims = %+v, %v", claims, err)
	}
	// Malformed payload is a hard error — the report never guesses.
	snaps[0].Payload = []byte(`{`)
	if _, err = ClaimsFromSnapshots(snaps); err == nil {
		t.Fatal("malformed snapshot must fail")
	}
}

func TestConfirmPaidStampsPaidAt(t *testing.T) {
	s := NewService() // legacy state-only mode (nil ledger)
	c, err := s.Submit("t1", "rsa-1", LumpSum, 1000, 5000, 55, 0, "v1", "maker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Decide(c.ID, "checker", true, "ok"); err != nil {
		t.Fatal(err)
	}
	if err = s.InstructPayment(c.ID, "cust-1"); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmPaid(c.ID, "pay-1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	if got.PaidAt.IsZero() {
		t.Fatal("ConfirmPaid must stamp paid_at")
	}
	if !got.PaidAt.After(got.DecidedAt) && !got.PaidAt.Equal(got.DecidedAt) {
		t.Fatalf("paid_at %v before decided_at %v", got.PaidAt, got.DecidedAt)
	}
}

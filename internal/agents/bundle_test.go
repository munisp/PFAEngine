package agents

// Wave 13 Track G (C5) tests: APA insurance bundling — bundle attachments
// on KPI activities (validation, idempotency-by-ref untouched), and the
// assessment's derived bundle_mix.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// bundleTestAgent seeds one accredited agent and returns its ID.
func bundleTestAgent(t *testing.T, e *Engine, tenant string) string {
	t.Helper()
	a := e.Accredit(tenant, "Ada Awabah", "0803", "LA", 250, time.Now())
	return a.ID
}

func TestBundleValidation(t *testing.T) {
	cases := []struct {
		name string
		b    Bundle
		ok   bool
	}{
		{"empty", Bundle{}, true},
		{"code only", Bundle{Code: "AWB-HEALTH"}, true},
		{"code+premium", Bundle{Code: "AWB_LIFE.2", PremiumKobo: money.NGN(1500)}, true},
		{"premium without code", Bundle{PremiumKobo: 1}, false},
		{"negative premium", Bundle{Code: "AWB-HEALTH", PremiumKobo: -1}, false},
		{"colon in code", Bundle{Code: "AWB:HEALTH"}, false},
		{"separator in code", Bundle{Code: "AWB\x1fHEALTH"}, false},
		{"space in code", Bundle{Code: "AWB HEALTH"}, false},
		{"too long", Bundle{Code: string(make([]byte, BundleCodeMaxLen+1))}, false},
	}
	for _, c := range cases {
		if err := c.b.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: Validate = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestRecordActivityWithBundle(t *testing.T) {
	e := NewEngine()
	tenant := "t-bundle"
	agentID := bundleTestAgent(t, e, tenant)
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

	// Bundle on an ENROLMENT attribution link (the Awabah point-of-sale).
	a, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-1", ActivityEnrolment, 0, "ref-1",
		Bundle{Code: "AWB-HEALTH", PremiumKobo: money.NGN(1500)}, now)
	if err != nil {
		t.Fatal(err)
	}
	if a.BundleCode != "AWB-HEALTH" || a.BundlePremiumKobo != money.NGN(1500) {
		t.Fatalf("activity = %+v", a)
	}

	// Invalid bundle rejects before any state change.
	if _, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-2", ActivityEnrolment, 0, "",
		Bundle{PremiumKobo: 5}, now); !errors.Is(err, ErrBadBundle) {
		t.Fatalf("invalid bundle = %v", err)
	}

	// Idempotency-by-ref is untouched: a repeat with the same ref returns
	// the original row (and does not double-count the bundle).
	dup, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-1", ActivityEnrolment, 0, "ref-1",
		Bundle{Code: "AWB-HEALTH", PremiumKobo: money.NGN(1500)}, now)
	if err != nil {
		t.Fatal(err)
	}
	if dup.ID != a.ID {
		t.Fatalf("ref replay minted %s, want %s", dup.ID, a.ID)
	}

	// A bundled CONTRIBUTION still feeds the KPI ladder with the pension
	// amount — the premium share is metadata, never money.
	if _, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-1", ActivityContribution,
		money.NGN(3000), "", Bundle{Code: "AWB-HEALTH", PremiumKobo: money.NGN(1500)}, now); err != nil {
		t.Fatal(err)
	}
	obs, err := e.MeasureKPI(tenant, agentID, "2026-Q4")
	if err != nil {
		t.Fatal(err)
	}
	if obs.MobilisedKobo != money.NGN(3000) {
		t.Fatalf("mobilised = %d, premium must not inflate it", obs.MobilisedKobo)
	}
}

func TestAssessKPIBundleMix(t *testing.T) {
	e := NewEngine()
	tenant := "t-mix"
	agentID := bundleTestAgent(t, e, tenant)
	inQ4 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	outside := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC) // 2027-Q1

	// Two AWB-HEALTH + one AWB-LIFE inside the quarter, one outside.
	for _, m := range []string{"rsa-1", "rsa-2"} {
		if _, err := e.RecordActivityWithBundle(tenant, agentID, m, ActivityEnrolment, 0, "",
			Bundle{Code: "AWB-HEALTH", PremiumKobo: money.NGN(1500)}, inQ4); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-3", ActivityEnrolment, 0, "",
		Bundle{Code: "AWB-LIFE", PremiumKobo: money.NGN(2000)}, inQ4); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-4", ActivityEnrolment, 0, "",
		Bundle{Code: "AWB-HEALTH", PremiumKobo: money.NGN(1500)}, outside); err != nil {
		t.Fatal(err)
	}

	a, err := e.AssessKPI(tenant, agentID, "2026-Q4", money.NGN(9000), inQ4)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.BundleMix) != 2 {
		t.Fatalf("bundle_mix = %v", a.BundleMix)
	}
	h := a.BundleMix["AWB-HEALTH"]
	if h.Count != 2 || h.PremiumKobo != money.NGN(3000) {
		t.Fatalf("AWB-HEALTH mix = %+v", h)
	}
	l := a.BundleMix["AWB-LIFE"]
	if l.Count != 1 || l.PremiumKobo != money.NGN(2000) {
		t.Fatalf("AWB-LIFE mix = %+v", l)
	}

	// The stored assessment (and the durable restore path via
	// LoadKPIAssessment) carry the same mix.
	stored, ok := e.Assessment(tenant, agentID, "2026-Q4")
	if !ok || len(stored.BundleMix) != 2 {
		t.Fatalf("stored assessment mix = %+v", stored.BundleMix)
	}
	e2 := NewEngine()
	e2.LoadAgent(e.Agents(tenant)[0])
	e2.LoadKPIAssessment(stored)
	restored, ok := e2.Assessment(tenant, agentID, "2026-Q4")
	if !ok || restored.BundleMix["AWB-HEALTH"].Count != 2 {
		t.Fatalf("restored mix = %+v", restored.BundleMix)
	}

	// A period with no bundled activities carries no bundle_mix.
	a2, err := e.AssessKPI(tenant, agentID, "2026-Q3", money.NGN(1000), inQ4)
	if err != nil {
		t.Fatal(err)
	}
	if a2.BundleMix != nil {
		t.Fatalf("empty mix must stay nil (omitempty): %v", a2.BundleMix)
	}
}

// TestBundlePersistenceWriteThrough proves the bundle attachment reaches
// the attached repo on the routable entry point and survives a DB-wins
// restore (store-level encoding round trip is covered in
// internal/store/agent_repo_bundle_test.go).
func TestBundlePersistenceWriteThrough(t *testing.T) {
	repo := &fakeRepo{}
	e := NewEngine()
	e.AttachRepo(repo)
	tenant := "t-persist"
	agentID := bundleTestAgent(t, e, tenant)
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

	if _, err := e.RecordActivityWithBundle(tenant, agentID, "rsa-1", ActivityEnrolment, 0, "ref-1",
		Bundle{Code: "AWB-ACCIDENT", PremiumKobo: money.NGN(1000)}, now); err != nil {
		t.Fatal(err)
	}
	if len(repo.activities) != 1 {
		t.Fatalf("write-through captured %d activities", len(repo.activities))
	}
	captured := repo.activities[0]
	if captured.BundleCode != "AWB-ACCIDENT" || captured.BundlePremiumKobo != money.NGN(1000) ||
		captured.Ref != "ref-1" {
		t.Fatalf("captured = %+v", captured)
	}

	// DB-wins restore: a fresh engine rehydrates the bundle fields.
	e2 := NewEngine()
	e2.AttachRepo(repo)
	e2.LoadAgent(e.Agents(tenant)[0])
	if err := e2.Restore(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	mix := e2.bundleMixLocked(tenant, agentID,
		time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if mix["AWB-ACCIDENT"].Count != 1 || mix["AWB-ACCIDENT"].PremiumKobo != money.NGN(1000) {
		t.Fatalf("restored mix = %v", mix)
	}
}

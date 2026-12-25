package store

// Wave 13 Track G (C5): ref-encoded bundle-metadata round trips for
// AgentRepo (no schema change — agent_activity.ref carries the bundle
// attachment; agent_kpi_assessment derives bundle_mix on read). Live-DB
// coverage is gated on TEST_DATABASE_URL with migrations through 0023;
// the unique per-run test tenant isolates the test from any dirty state.

import (
	"context"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/money"
)

func TestActivityRefBundleCodec(t *testing.T) {
	// No bundle: the caller ref passes through unchanged.
	a := agents.Activity{ID: "aga-1", Ref: "ref-1"}
	if got := encodeActivityRef(a); got != "ref-1" {
		t.Fatalf("plain ref encoded to %q", got)
	}
	ref, code, prem := decodeActivityRef("ref-1")
	if ref != "ref-1" || code != "" || prem != 0 {
		t.Fatalf("plain decode = %q %q %d", ref, code, prem)
	}

	// Caller ref + bundle: deterministic encoding round-trips.
	b := agents.Activity{ID: "aga-2", Ref: "ref-2", BundleCode: "AWB-HEALTH", BundlePremiumKobo: money.NGN(1500)}
	enc := encodeActivityRef(b)
	if enc != "ref-2\x1fbundle:AWB-HEALTH:150000" {
		t.Fatalf("encoded = %q", enc)
	}
	ref, code, prem = decodeActivityRef(enc)
	if ref != "ref-2" || code != "AWB-HEALTH" || prem != money.NGN(1500) {
		t.Fatalf("decode = %q %q %d", ref, code, prem)
	}

	// No caller ref + bundle: the activity-id suffix keeps rows distinct.
	c := agents.Activity{ID: "aga-3", BundleCode: "AWB-LIFE", BundlePremiumKobo: money.NGN(2000)}
	d := agents.Activity{ID: "aga-4", BundleCode: "AWB-LIFE", BundlePremiumKobo: money.NGN(2000)}
	encC, encD := encodeActivityRef(c), encodeActivityRef(d)
	if encC == encD {
		t.Fatalf("ref-less bundle rows must encode distinctly: %q", encC)
	}
	ref, code, prem = decodeActivityRef(encC)
	if ref != "" || code != "AWB-LIFE" || prem != money.NGN(2000) {
		t.Fatalf("ref-less decode = %q %q %d", ref, code, prem)
	}
}

func TestAgentRepoBundleRoundTrip(t *testing.T) {
	repo, _, tenant := openAgentRepo(t)
	ctx := context.Background()
	inQ4 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	outside := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC) // 2027-Q1

	rows := []agents.Activity{
		{ID: "aga-1", TenantID: tenant, AgentID: "agt-1", RSAID: "m-1",
			Kind: agents.ActivityEnrolment, At: inQ4, Ref: "ref-1",
			BundleCode: "AWB-HEALTH", BundlePremiumKobo: money.NGN(1500)},
		// Same product, no caller ref: must NOT dedupe against ref-1 or
		// its own sibling (the id suffix keeps ref-less rows distinct).
		{ID: "aga-2", TenantID: tenant, AgentID: "agt-1", RSAID: "m-2",
			Kind: agents.ActivityEnrolment, At: inQ4,
			BundleCode: "AWB-HEALTH", BundlePremiumKobo: money.NGN(1500)},
		{ID: "aga-3", TenantID: tenant, AgentID: "agt-1", RSAID: "m-3",
			Kind: agents.ActivityContribution, Amount: money.NGN(3000), At: inQ4,
			BundleCode: "AWB-LIFE", BundlePremiumKobo: money.NGN(2000)},
		// Outside the window: must not leak into the 2026-Q4 mix.
		{ID: "aga-4", TenantID: tenant, AgentID: "agt-1", RSAID: "m-4",
			Kind: agents.ActivityEnrolment, At: outside,
			BundleCode: "AWB-HEALTH", BundlePremiumKobo: money.NGN(1500)},
		// No bundle: the ref passes through untouched.
		{ID: "aga-5", TenantID: tenant, AgentID: "agt-1", RSAID: "m-5",
			Kind: agents.ActivityEnrolment, At: inQ4, Ref: "ref-5"},
	}
	for _, a := range rows {
		if err := repo.SaveActivity(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	// Ref idempotency survives the encoding: a repeat of ref-1 (new ID,
	// same bundle) is a no-op.
	dup := rows[0]
	dup.ID = "aga-9"
	if err := repo.SaveActivity(ctx, dup); err != nil {
		t.Fatal(err)
	}

	all, err := repo.LoadActivities(ctx, tenant, "agt-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Fatalf("LoadActivities = %d rows, want 5 (ref replay must be a no-op)", len(all))
	}
	for _, a := range all {
		switch a.ID {
		case "aga-1":
			if a.Ref != "ref-1" || a.BundleCode != "AWB-HEALTH" || a.BundlePremiumKobo != money.NGN(1500) {
				t.Fatalf("aga-1 decoded = %+v", a)
			}
		case "aga-2":
			if a.Ref != "" || a.BundleCode != "AWB-HEALTH" {
				t.Fatalf("aga-2 decoded = %+v", a)
			}
		case "aga-5":
			if a.Ref != "ref-5" || a.BundleCode != "" || a.BundlePremiumKobo != 0 {
				t.Fatalf("aga-5 decoded = %+v", a)
			}
		}
	}

	// The assessment's bundle_mix derives from the activity log on read:
	// 2026-Q4 sees AWB-HEALTH x2 (300000 kobo) + AWB-LIFE x1 (200000).
	asm := agents.KPIAssessment{
		ID: "agk-1", TenantID: tenant, AgentID: "agt-1", Period: "2026-Q4",
		Band: agents.BandB, AssessedAt: inQ4,
	}
	if err := repo.SaveAssessment(ctx, asm); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadAssessments(ctx, tenant, "agt-1", "2026-Q4")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("LoadAssessments = %v", loaded)
	}
	mix := loaded[0].BundleMix
	if len(mix) != 2 {
		t.Fatalf("bundle_mix = %v", mix)
	}
	if h := mix["AWB-HEALTH"]; h.Count != 2 || h.PremiumKobo != money.NGN(3000) {
		t.Fatalf("AWB-HEALTH mix = %+v", h)
	}
	if l := mix["AWB-LIFE"]; l.Count != 1 || l.PremiumKobo != money.NGN(2000) {
		t.Fatalf("AWB-LIFE mix = %+v", l)
	}

	// The out-of-window activity lands in 2027-Q1's mix instead.
	asm2 := agents.KPIAssessment{
		ID: "agk-2", TenantID: tenant, AgentID: "agt-1", Period: "2027-Q1",
		Band: agents.BandC, AssessedAt: outside,
	}
	if err := repo.SaveAssessment(ctx, asm2); err != nil {
		t.Fatal(err)
	}
	loaded2, err := repo.LoadAssessments(ctx, tenant, "agt-1", "2027-Q1")
	if err != nil || len(loaded2) != 1 {
		t.Fatalf("LoadAssessments 2027-Q1 = %v, %v", loaded2, err)
	}
	if mix2 := loaded2[0].BundleMix; len(mix2) != 1 || mix2["AWB-HEALTH"].Count != 1 {
		t.Fatalf("2027-Q1 mix = %v", mix2)
	}
}

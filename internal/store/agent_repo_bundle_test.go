package store

// Wave 14 Track C: APA bundle metadata as real columns (migration
// 0032_agent_bundle.sql) — new writes store the plain caller ref plus
// bundle_code/bundle_premium_kobo; reads serve the columns first and
// fall back to the Wave-13 ref-codec (C5 stopgap) for pre-0032 rows the
// backfill has not (or could not) clean. Live-DB coverage is gated on
// TEST_DATABASE_URL with migrations through 0032; the unique per-run
// test tenant isolates the test from any dirty state.

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/money"
)

func TestActivityRefBundleCodec(t *testing.T) {
	// Plain refs (every Wave-14 write) decode unchanged, no bundle.
	ref, code, prem := decodeActivityRef("ref-1")
	if ref != "ref-1" || code != "" || prem != 0 {
		t.Fatalf("plain decode = %q %q %d", ref, code, prem)
	}

	// Legacy caller-ref encoding round-trips out of the stored ref.
	ref, code, prem = decodeActivityRef("ref-2\x1fbundle:AWB-HEALTH:150000")
	if ref != "ref-2" || code != "AWB-HEALTH" || prem != money.NGN(1500) {
		t.Fatalf("legacy decode = %q %q %d", ref, code, prem)
	}

	// Legacy ref-less encoding: the activity-id suffix is dropped, the
	// caller ref decodes to "".
	ref, code, prem = decodeActivityRef("\x1fbundle:AWB-LIFE:200000\x1faga-4")
	if ref != "" || code != "AWB-LIFE" || prem != money.NGN(2000) {
		t.Fatalf("ref-less legacy decode = %q %q %d", ref, code, prem)
	}

	// Fail-closed on malformed metadata (matches the 0032 backfill's
	// numeric guard): no bundle, plain ref returned.
	ref, code, prem = decodeActivityRef("ref-x\x1fbundle:AWB-GAP:notanum")
	if ref != "ref-x" || code != "" || prem != 0 {
		t.Fatalf("malformed decode = %q %q %d", ref, code, prem)
	}
}

// TestAgentRepoBundleRoundTrip covers the Wave-14 write path: bundle
// columns populated, the stored ref stays plain, ref idempotency is
// preserved, and ref-less bundle rows no longer need a synthetic ref —
// agent_activity_ref_uniq is partial (WHERE ref <> ”) so two ”-ref
// rows never collapse.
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
		// its own sibling — both store ref='' and the partial unique
		// index exempts them (Wave 13 needed a synthetic ref for this).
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
	// Ref idempotency: a repeat of ref-1 (new ID, same bundle) is a no-op.
	dup := rows[0]
	dup.ID = "aga-9"
	if err := repo.SaveActivity(ctx, dup); err != nil {
		t.Fatal(err)
	}

	// New writes store the PLAIN caller ref and real bundle columns —
	// no Wave-13 ref encoding anywhere.
	err := repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		var encoded int
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM agent_activity
			WHERE tenant_id = $1 AND position((chr(31) || 'bundle:') IN ref) > 0`,
			tenant).Scan(&encoded); err != nil {
			return err
		}
		if encoded != 0 {
			t.Fatalf("new writes must never ref-encode: %d rows encoded", encoded)
		}
		var ref1, code1 string
		var prem1 int64
		if err := tx.QueryRowContext(ctx, `
			SELECT ref, bundle_code, bundle_premium_kobo FROM agent_activity
			WHERE tenant_id = $1 AND id = 'aga-1'`, tenant).
			Scan(&ref1, &code1, &prem1); err != nil {
			return err
		}
		if ref1 != "ref-1" || code1 != "AWB-HEALTH" || prem1 != int64(money.NGN(1500)) {
			t.Fatalf("stored row = ref %q code %q prem %d", ref1, code1, prem1)
		}
		var ref2 string
		if err := tx.QueryRowContext(ctx, `
			SELECT ref FROM agent_activity WHERE tenant_id = $1 AND id = 'aga-2'`,
			tenant).Scan(&ref2); err != nil {
			return err
		}
		if ref2 != "" {
			t.Fatalf("ref-less row stored ref = %q, want '' (no synthetic ref)", ref2)
		}
		return nil
	})
	if err != nil {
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
			if a.Ref != "" || a.BundleCode != "AWB-HEALTH" || a.BundlePremiumKobo != money.NGN(1500) {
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

// TestAgentRepoBundleLegacyRefFallback covers rows written before
// migration 0032 (or deliberately skipped by its backfill): the bundle
// metadata is still ref-encoded, so reads must decode it via the
// Wave-13 codec — both the caller-ref and the ref-less encodings.
func TestAgentRepoBundleLegacyRefFallback(t *testing.T) {
	repo, _, tenant := openAgentRepo(t)
	ctx := context.Background()
	inQ4 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

	err := repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO agent_activity
				(id, tenant_id, agent_id, member_id, activity_kind, amount_kobo, occurred_at, ref)
			VALUES
				('leg-1', $1, 'agt-1', 'm-1', 'ENROLMENT', 0, $2, 'ref-9' || chr(31) || 'bundle:AWB-HEALTH:150000'),
				('leg-2', $1, 'agt-1', 'm-2', 'ENROLMENT', 0, $2, chr(31) || 'bundle:AWB-LIFE:200000' || chr(31) || 'leg-2')`,
			tenant, inQ4)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	all, err := repo.LoadActivities(ctx, tenant, "agt-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("LoadActivities = %d rows, want 2", len(all))
	}
	for _, a := range all {
		switch a.ID {
		case "leg-1":
			if a.Ref != "ref-9" || a.BundleCode != "AWB-HEALTH" || a.BundlePremiumKobo != money.NGN(1500) {
				t.Fatalf("leg-1 decoded = %+v", a)
			}
		case "leg-2":
			if a.Ref != "" || a.BundleCode != "AWB-LIFE" || a.BundlePremiumKobo != money.NGN(2000) {
				t.Fatalf("leg-2 decoded = %+v", a)
			}
		}
	}

	// The derived bundle mix sees the legacy rows too.
	asm := agents.KPIAssessment{
		ID: "agk-1", TenantID: tenant, AgentID: "agt-1", Period: "2026-Q4",
		Band: agents.BandB, AssessedAt: inQ4,
	}
	if err := repo.SaveAssessment(ctx, asm); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadAssessments(ctx, tenant, "agt-1", "2026-Q4")
	if err != nil || len(loaded) != 1 {
		t.Fatalf("LoadAssessments = %v, %v", loaded, err)
	}
	if mix := loaded[0].BundleMix; len(mix) != 2 ||
		mix["AWB-HEALTH"].PremiumKobo != money.NGN(1500) ||
		mix["AWB-LIFE"].PremiumKobo != money.NGN(2000) {
		t.Fatalf("legacy bundle_mix = %v", mix)
	}
}

// TestAgentRepoBundleBackfillMigration runs the real 0032 migration
// artifact against legacy ref-encoded rows: the columns must be set and
// the ref cleaned back to its plain form (idempotent re-run included).
func TestAgentRepoBundleBackfillMigration(t *testing.T) {
	repo, _, tenant := openAgentRepo(t)
	ctx := context.Background()
	inQ4 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

	mig, err := os.ReadFile("../../db/migrations/0032_agent_bundle.sql")
	if err != nil {
		t.Fatal(err)
	}
	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO agent_activity
				(id, tenant_id, agent_id, member_id, activity_kind, amount_kobo, occurred_at, ref)
			VALUES
				('bf-1', $1, 'agt-1', 'm-1', 'ENROLMENT', 0, $2, 'ref-9' || chr(31) || 'bundle:AWB-HEALTH:150000'),
				('bf-2', $1, 'agt-1', 'm-2', 'ENROLMENT', 0, $2, chr(31) || 'bundle:AWB-LIFE:200000' || chr(31) || 'bf-2'),
				('bf-3', $1, 'agt-1', 'm-3', 'ENROLMENT', 0, $2, 'ref-plain')`,
			tenant, inQ4); err != nil {
			return err
		}
		// Run the migration twice: the backfill must be idempotent.
		if _, err := tx.ExecContext(ctx, string(mig)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, string(mig))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, ref, bundle_code, bundle_premium_kobo FROM agent_activity
			WHERE tenant_id = $1 ORDER BY id`, tenant)
		if err != nil {
			return err
		}
		defer rows.Close()
		type row struct {
			ref, code string
			prem      int64
		}
		got := map[string]row{}
		for rows.Next() {
			var id string
			var r row
			if err := rows.Scan(&id, &r.ref, &r.code, &r.prem); err != nil {
				return err
			}
			got[id] = r
		}
		if err := rows.Err(); err != nil {
			return err
		}
		want := map[string]row{
			"bf-1": {"ref-9", "AWB-HEALTH", 150000},
			"bf-2": {"", "AWB-LIFE", 200000},
			"bf-3": {"ref-plain", "", 0},
		}
		for id, w := range want {
			if got[id] != w {
				t.Fatalf("%s backfilled = %v, want %v", id, got[id], w)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Post-backfill reads come from the columns (same values, plain refs).
	all, err := repo.LoadActivities(ctx, tenant, "agt-1", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("LoadActivities = %v, %v", all, err)
	}
	for _, a := range all {
		if a.ID == "bf-1" && (a.Ref != "ref-9" || a.BundleCode != "AWB-HEALTH" || a.BundlePremiumKobo != money.NGN(1500)) {
			t.Fatalf("bf-1 post-backfill = %+v", a)
		}
	}
}

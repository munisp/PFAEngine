package store

// Wave 33 Track 5: CreditScoreRepo coverage — Postgres round-trip for
// the pension-score consent register, WORM score snapshots and the WORM
// partner-pull audit (db/migrations/0048_creditscore.sql), plus the
// DB-level guard triggers (consent one-way GRANTED -> REVOKED; snapshots
// and pulls append-only). Live-DB tests are gated on TEST_DATABASE_URL
// with db/migrations applied through 0048 and use a unique tenant prefix
// (the tables are WORM/guarded, so residue cleanup is impossible by
// design — the unique per-run tenant is the isolation).

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/creditscore"
)

func openCreditScoreRepo(t *testing.T) (*CreditScoreRepo, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tenant := "csrepo-" + time.Now().Format("20060102150405.000000000")
	return NewCreditScoreRepo(db), tenant
}

func csConsent(tenant, id string) creditscore.Consent {
	return creditscore.Consent{
		TenantID: tenant, ID: id, RSAID: "rsa-1", Partner: "partnerA",
		Scope: creditscore.ScopeScorePlusHistory, Status: creditscore.ConsentGranted,
		GrantedAt: time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC),
		ExpiresAt: time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC),
	}
}

func TestCreditScoreRepoNilSafe(t *testing.T) {
	var repo *CreditScoreRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveConsent(ctx, csConsent("t", "cc-1")); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadConsents(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadConsents = %v, %v", rows, err)
	}
	if err := repo.SaveSnapshot(ctx, creditscore.Snapshot{TenantID: "t", ID: "css-1"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := repo.LatestSnapshot(ctx, "t", "rsa-1"); err != nil || ok {
		t.Fatalf("nil LatestSnapshot = %v, %v", ok, err)
	}
	if err := repo.RecordPull(ctx, creditscore.Pull{TenantID: "t", ID: "csp-1"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := repo.LoadPulls(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadPulls = %v, %v", rows, err)
	}
}

func TestCreditScoreRepoConsentRoundTrip(t *testing.T) {
	repo, tenant := openCreditScoreRepo(t)
	ctx := context.Background()

	c := csConsent(tenant, "cc-000001")
	if err := repo.SaveConsent(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadConsents(ctx, tenant)
	if err != nil || len(rows) != 1 {
		t.Fatalf("LoadConsents = %+v, %v", rows, err)
	}
	got := rows[0]
	if got.ID != c.ID || got.RSAID != "rsa-1" || got.Partner != "partnerA" ||
		got.Scope != creditscore.ScopeScorePlusHistory || got.Status != creditscore.ConsentGranted ||
		got.RevokedAt != nil {
		t.Fatalf("consent round-trip = %+v", got)
	}

	// Revocation: the ONLY permitted update (guard trigger narrows it).
	rev := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	got.Status = creditscore.ConsentRevoked
	got.RevokedAt = &rev
	if err := repo.SaveConsent(ctx, got); err != nil {
		t.Fatalf("revoke persist: %v", err)
	}
	rows, err = repo.LoadConsents(ctx, tenant)
	if err != nil || len(rows) != 1 {
		t.Fatalf("after revoke: %+v, %v", rows, err)
	}
	if rows[0].Status != creditscore.ConsentRevoked || rows[0].RevokedAt == nil {
		t.Fatalf("revoked row = %+v", rows[0])
	}

	// The guard rejects re-opening a REVOKED consent.
	reopened := rows[0]
	reopened.Status = creditscore.ConsentGranted
	reopened.RevokedAt = nil
	if err := repo.SaveConsent(ctx, reopened); err == nil {
		t.Fatal("re-opening a REVOKED consent must be rejected by the guard trigger")
	}
}

func TestCreditScoreRepoConsentGuardRejectsFieldMutation(t *testing.T) {
	repo, tenant := openCreditScoreRepo(t)
	ctx := context.Background()
	if err := repo.SaveConsent(ctx, csConsent(tenant, "cc-000001")); err != nil {
		t.Fatal(err)
	}
	// Direct SQL: widening the scope must be rejected even though the
	// repo's upsert only writes status/revoked_at.
	err := repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE credit_consent SET scope = 'score_only' WHERE tenant_id = $1 AND id = 'cc-000001'`, tenant)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "credit_consent") {
		t.Fatalf("scope mutation = %v, want guard rejection", err)
	}
	// DELETE is rejected (nodelete trigger).
	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`DELETE FROM credit_consent WHERE tenant_id = $1 AND id = 'cc-000001'`, tenant)
		return err
	})
	if err == nil {
		t.Fatal("consent DELETE must be rejected")
	}
}

func TestCreditScoreRepoSnapshotAndPullWORM(t *testing.T) {
	repo, tenant := openCreditScoreRepo(t)
	ctx := context.Background()

	s1 := creditscore.Snapshot{
		TenantID: tenant, ID: "css-1", RSAID: "rsa-1", Score: 845, Band: "EXCELLENT",
		Features:   creditscore.Features{MonthsActive: 36, StreakMax: 36, CoverageBp: 10000},
		InputsHash: "deadbeef", ComputedAt: time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC),
	}
	s2 := s1
	s2.ID, s2.Score, s2.Band = "css-2", 840, "EXCELLENT"
	s2.ComputedAt = s1.ComputedAt.Add(25 * time.Hour)
	if err := repo.SaveSnapshot(ctx, s1); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSnapshot(ctx, s1); err != nil { // first-write-wins retry
		t.Fatal(err)
	}
	if err := repo.SaveSnapshot(ctx, s2); err != nil {
		t.Fatal(err)
	}
	latest, ok, err := repo.LatestSnapshot(ctx, tenant, "rsa-1")
	if err != nil || !ok {
		t.Fatalf("LatestSnapshot = %v, %v", ok, err)
	}
	if latest.ID != "css-2" || latest.Score != 840 || latest.Features.MonthsActive != 36 {
		t.Fatalf("latest = %+v", latest)
	}
	if _, ok, err := repo.LatestSnapshot(ctx, tenant, "rsa-nobody"); err != nil || ok {
		t.Fatalf("unknown rsa = %v, %v", ok, err)
	}
	// WORM: snapshot UPDATE and DELETE rejected.
	for _, q := range []string{
		`UPDATE credit_score_snapshot SET score = 300 WHERE tenant_id = $1 AND id = 'css-1'`,
		`DELETE FROM credit_score_snapshot WHERE tenant_id = $1 AND id = 'css-1'`,
	} {
		err := repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, q, tenant)
			return err
		})
		if err == nil {
			t.Fatalf("WORM violation allowed: %s", q)
		}
	}

	p := creditscore.Pull{
		TenantID: tenant, ID: "csp-1", RSAID: "rsa-1", Partner: "partnerA",
		Scope: creditscore.ScopeScoreOnly, ConsentID: "cc-000001",
		PulledAt: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
	}
	if err := repo.RecordPull(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordPull(ctx, p); err != nil { // idempotent retry
		t.Fatal(err)
	}
	pulls, err := repo.LoadPulls(ctx, tenant)
	if err != nil || len(pulls) != 1 {
		t.Fatalf("LoadPulls = %+v, %v", pulls, err)
	}
	if pulls[0].Partner != "partnerA" || pulls[0].Scope != creditscore.ScopeScoreOnly ||
		pulls[0].ConsentID != "cc-000001" {
		t.Fatalf("pull = %+v", pulls[0])
	}
	// WORM: pull audit UPDATE/DELETE rejected.
	for _, q := range []string{
		`UPDATE credit_score_pull SET partner = 'partnerX' WHERE tenant_id = $1 AND id = 'csp-1'`,
		`DELETE FROM credit_score_pull WHERE tenant_id = $1 AND id = 'csp-1'`,
	} {
		err := repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, q, tenant)
			return err
		})
		if err == nil {
			t.Fatalf("WORM violation allowed: %s", q)
		}
	}
}

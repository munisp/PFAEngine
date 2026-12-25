package store

// Wave 12 (Track A) PCC persistence: Postgres round-trip for PCCRepo
// (create -> refresh -> submit -> issue -> expire upserts, reads,
// LoadAll), the one-active-application-per-employer/year partial unique
// index, and the guarded upsert that keeps ISSUED rows immutable except
// for the expire transition. Live-DB coverage is gated on
// TEST_DATABASE_URL with db/migrations applied through 0024_pcc.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/pcc"
)

func openPCCRepo(t *testing.T) (*PCCRepo, string) {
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
	tenant := "pcc-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the pcc-repo- test-tenant
	// prefix, never real data.
	if _, err := db.sql.ExecContext(context.Background(),
		`DELETE FROM pcc_application WHERE tenant_id LIKE 'pcc-repo-%'`); err != nil {
		t.Fatal(err)
	}
	return NewPCCRepo(db), tenant
}

func pccDraft(tenant, id, employer string, year int) pcc.Application {
	return pcc.Application{
		TenantID: tenant, ID: id, EmployerID: employer, PeriodYear: year,
		Status:    pcc.StatusDraft,
		CreatedAt: time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
	}
}

func TestPCCRepoNilSafe(t *testing.T) {
	var repo *PCCRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.Save(ctx, pccDraft("t", "pcc-1", "emp-1", 2025)); err != nil {
		t.Fatal(err)
	}
	if app, found, err := repo.Get(ctx, "t", "pcc-1"); err != nil || found {
		t.Fatalf("nil Get = %+v, %v, %v", app, found, err)
	}
	if rows, err := repo.LoadAll(ctx, "t"); err != nil || rows != nil {
		t.Fatalf("nil LoadAll = %v, %v", rows, err)
	}
}

func TestPCCRepoRoundTrip(t *testing.T) {
	repo, tenant := openPCCRepo(t)
	ctx := context.Background()

	// Create (DRAFT, no evidence yet — NULL jsonb).
	app := pccDraft(tenant, tenant+"-pcc-1", "emp-1", 2025)
	if err := repo.Save(ctx, app); err != nil {
		t.Fatal(err)
	}
	got, found, err := repo.Get(ctx, tenant, app.ID)
	if err != nil || !found {
		t.Fatalf("Get = %+v, %v, %v", got, found, err)
	}
	if got.Status != pcc.StatusDraft || got.Evidence != nil || got.SubmittedAt != nil {
		t.Fatalf("draft round-trip %+v", got)
	}

	// Refresh -> EVIDENCE_READY with the pack payload in jsonb.
	ev := pcc.Evidence{
		GeneratedAt: time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC),
		PeriodYear:  2025,
		Remittance: pcc.RemittanceEvidence{
			Source: "penalty-ledger", OutstandingPenaltyCharges: 0,
			PenaltiesOutstandingKobo: 0, PeriodsWithArrears: 0, Clear: true,
		},
		GroupLife: pcc.GroupLifeEvidence{Source: "group-life-registry", Valid: true, Detail: "policy GL-9"},
		Findings:  []string{"clean remittance record"},
	}
	now := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	app.Status = pcc.StatusEvidenceReady
	app.Evidence = &ev
	app.ContributionsClear = true
	app.GroupLifeValid = true
	app.PenaltiesOutstanding = money.Kobo(0)
	app.UpdatedAt = now
	if err := repo.Save(ctx, app); err != nil {
		t.Fatal(err)
	}
	got, _, _ = repo.Get(ctx, tenant, app.ID)
	if got.Status != pcc.StatusEvidenceReady || !got.ContributionsClear || !got.GroupLifeValid {
		t.Fatalf("refreshed %+v", got)
	}
	if got.Evidence == nil || got.Evidence.GroupLife.Detail != "policy GL-9" || !got.Evidence.Remittance.Clear {
		t.Fatalf("evidence %+v", got.Evidence)
	}

	// Submit -> SUBMITTED (dual-control maker recorded).
	app.Status = pcc.StatusSubmitted
	app.SubmittedBy = "maker-ada"
	app.SubmittedAt = &now
	if err := repo.Save(ctx, app); err != nil {
		t.Fatal(err)
	}

	// Approve -> ISSUED with cert ref + one-year validity.
	exp := now.AddDate(1, 0, 0)
	app.Status = pcc.StatusIssued
	app.ReviewedBy = "checker-bola"
	app.ReviewedAt = &now
	app.CertRef = "PCC-" + tenant + "-2025-1"
	app.IssuedAt = &now
	app.ExpiresAt = &exp
	if err := repo.Save(ctx, app); err != nil {
		t.Fatal(err)
	}
	got, _, _ = repo.Get(ctx, tenant, app.ID)
	if got.Status != pcc.StatusIssued || got.CertRef != app.CertRef ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("issued %+v", got)
	}

	// LoadAll sees the tenant's rows.
	rows, err := repo.LoadAll(ctx, tenant)
	if err != nil || len(rows) != 1 || rows[0].ID != app.ID {
		t.Fatalf("LoadAll = %v, %v", rows, err)
	}
	// Tenant scoping: another tenant sees nothing.
	if rows, err := repo.LoadAll(ctx, tenant+"-other"); err != nil || len(rows) != 0 {
		t.Fatalf("cross-tenant LoadAll = %v, %v", rows, err)
	}
}

func TestPCCRepoIssuedImmutabilityGuard(t *testing.T) {
	repo, tenant := openPCCRepo(t)
	ctx := context.Background()

	now := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	exp := now.AddDate(1, 0, 0)
	issued := pccDraft(tenant, tenant+"-pcc-1", "emp-1", 2025)
	issued.Status = pcc.StatusIssued
	issued.CertRef = "PCC-" + tenant + "-2025-1"
	issued.IssuedAt = &now
	issued.ExpiresAt = &exp
	if err := repo.Save(ctx, issued); err != nil {
		t.Fatal(err)
	}

	// A tampered ISSUED row (rewritten cert ref / notes / status) must NOT
	// overwrite the certificate of record — the guarded upsert is a no-op.
	tampered := issued
	tampered.CertRef = "PCC-FORGED"
	tampered.Notes = "forged"
	tampered.Status = pcc.StatusDraft
	if err := repo.Save(ctx, tampered); err != nil {
		t.Fatal(err)
	}
	got, _, _ := repo.Get(ctx, tenant, issued.ID)
	if got.CertRef != issued.CertRef || got.Notes != "" || got.Status != pcc.StatusIssued {
		t.Fatalf("ISSUED row was rewritten: %+v", got)
	}

	// The ONLY permitted transition is ISSUED -> EXPIRED, carrying the
	// certificate fields through unchanged.
	expired := issued
	expired.Status = pcc.StatusExpired
	expired.UpdatedAt = now.AddDate(1, 0, 1)
	if err := repo.Save(ctx, expired); err != nil {
		t.Fatal(err)
	}
	got, _, _ = repo.Get(ctx, tenant, issued.ID)
	if got.Status != pcc.StatusExpired {
		t.Fatalf("expire transition rejected: %+v", got)
	}

	// EXPIRED is terminal: no further rewrite.
	back := got
	back.Status = pcc.StatusIssued
	back.Notes = "revived"
	if err := repo.Save(ctx, back); err != nil {
		t.Fatal(err)
	}
	got, _, _ = repo.Get(ctx, tenant, issued.ID)
	if got.Status != pcc.StatusExpired || got.Notes != "" {
		t.Fatalf("EXPIRED row was rewritten: %+v", got)
	}
}

func TestPCCRepoActiveUniqueIndex(t *testing.T) {
	repo, tenant := openPCCRepo(t)
	ctx := context.Background()

	// One ACTIVE application per employer per year (0024 partial unique
	// index): a second active row for the same employer/year violates it.
	if err := repo.Save(ctx, pccDraft(tenant, tenant+"-pcc-1", "emp-1", 2025)); err != nil {
		t.Fatal(err)
	}
	dup := pccDraft(tenant, tenant+"-pcc-2", "emp-1", 2025)
	if err := repo.Save(ctx, dup); err == nil {
		t.Fatal("second active application for employer/year must violate the unique index")
	}

	// A REJECTED row frees the slot (terminal statuses are excluded from
	// the partial index).
	rejected := pccDraft(tenant, tenant+"-pcc-3", "emp-1", 2025)
	rejected.Status = pcc.StatusRejected
	if err := repo.Save(ctx, rejected); err != nil {
		t.Fatal(err)
	}
	// Same employer, different year is fine.
	if err := repo.Save(ctx, pccDraft(tenant, tenant+"-pcc-4", "emp-1", 2026)); err != nil {
		t.Fatal(err)
	}
	// Different employer, same year is fine.
	if err := repo.Save(ctx, pccDraft(tenant, tenant+"-pcc-5", "emp-2", 2025)); err != nil {
		t.Fatal(err)
	}
}

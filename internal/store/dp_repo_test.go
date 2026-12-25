package store

// Wave 13 (Track C) data-protection persistence: Postgres round-trip for
// DPRepo (register -> mutate upserts -> LoadAll, the contract
// dataprotection.Engine.Restore consumes) across all six
// 0028_dataprotection.sql tables, plus the one-ACTIVE-DPO partial unique
// index. Live-DB coverage is gated on TEST_DATABASE_URL with
// db/migrations applied through 0028_dataprotection.sql.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/dataprotection"
)

func openDPRepo(t *testing.T) (*DPRepo, string) {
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
	tenant := "dp-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the dp-repo- test-tenant
	// prefix, never real data.
	for _, q := range []string{
		`DELETE FROM dp_dpo WHERE tenant_id LIKE 'dp-repo-%'`,
		`DELETE FROM dp_dpia WHERE tenant_id LIKE 'dp-repo-%'`,
		`DELETE FROM dp_processor WHERE tenant_id LIKE 'dp-repo-%'`,
		`DELETE FROM dp_audit_return WHERE tenant_id LIKE 'dp-repo-%'`,
		`DELETE FROM dp_breach WHERE tenant_id LIKE 'dp-repo-%'`,
		`DELETE FROM dp_vapt WHERE tenant_id LIKE 'dp-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewDPRepo(db), tenant
}

func TestDPRepoRoundTrip(t *testing.T) {
	repo, tenant := openDPRepo(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// nil repo is a safe no-op.
	var nilRepo *DPRepo
	if err := nilRepo.SaveDPO(ctx, dataprotection.DPO{}); err != nil {
		t.Fatalf("nil repo must be a no-op: %v", err)
	}
	if res, err := nilRepo.LoadAll(ctx, tenant); err != nil || len(res.DPOs) != 0 {
		t.Fatalf("nil repo LoadAll = %+v, %v", res, err)
	}

	// DPO: insert, then a supersession flip (update path).
	dpo := dataprotection.DPO{
		TenantID: tenant, ID: "dpo-000001", Name: "Ada Obi", Email: "ada@pfa.ng",
		Phone: "+2348012345678", AppointedAt: now, Active: true,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveDPO(ctx, dpo); err != nil {
		t.Fatal(err)
	}
	dpo.Active = false
	if err := repo.SaveDPO(ctx, dpo); err != nil {
		t.Fatal(err)
	}

	// DPIA: draft then approval timestamps.
	review := time.Date(2028, 1, 31, 0, 0, 0, 0, time.UTC)
	dpia := dataprotection.DPIA{
		TenantID: tenant, ID: "dpia-000001", Title: "RSA biodata",
		Purpose: "pension administration", Risk: dataprotection.RiskHigh,
		Mitigations: "encryption", Status: dataprotection.DPIADraft,
		ReviewDue: review, CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveDPIA(ctx, dpia); err != nil {
		t.Fatal(err)
	}
	dpia.Status = dataprotection.DPIAApproved
	dpia.ApprovedBy = "dpo-ada"
	dpia.ApprovedAt = &now
	if err := repo.SaveDPIA(ctx, dpia); err != nil {
		t.Fatal(err)
	}

	// Processor agreement.
	proc := dataprotection.ProcessorAgreement{
		TenantID: tenant, ID: "proc-000001", Vendor: "Termii", Purpose: "SMS dispatch",
		SignedOn:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresOn: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveProcessor(ctx, proc); err != nil {
		t.Fatal(err)
	}

	// Audit return: opened then submitted.
	ret := dataprotection.AuditReturn{
		TenantID: tenant, ID: "ar-2026", Year: 2026,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveAuditReturn(ctx, ret); err != nil {
		t.Fatal(err)
	}
	ret.Submitted = true
	ret.SubmittedAt = &now
	ret.Ref = "NDPC-AR-2027-0042"
	if err := repo.SaveAuditReturn(ctx, ret); err != nil {
		t.Fatal(err)
	}

	// Breach: opened, NDPC + subject notifications, closed.
	br := dataprotection.Breach{
		TenantID: tenant, ID: "br-000001", DetectedAt: now,
		Description: "member CSV emailed to wrong vendor", AffectedCount: 412,
		Severity: dataprotection.SeverityHigh, Status: dataprotection.BreachOpen,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveBreach(ctx, br); err != nil {
		t.Fatal(err)
	}
	br.Status = dataprotection.BreachClosed
	br.NDPCNotifiedAt = &now
	br.SubjectsNotifiedAt = &now
	if err := repo.SaveBreach(ctx, br); err != nil {
		t.Fatal(err)
	}

	// VAPT: running engagement (NULL completed_on) then a completed one.
	vOpen := dataprotection.VAPTEngagement{
		TenantID: tenant, ID: "vapt-000001", Vendor: "CyberSec Ltd",
		Scope: "internet-facing estate", StartedOn: time.Date(2027, 2, 25, 0, 0, 0, 0, time.UTC),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveVAPT(ctx, vOpen); err != nil {
		t.Fatal(err)
	}
	completed := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	retest := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	vDone := dataprotection.VAPTEngagement{
		TenantID: tenant, ID: "vapt-000002", Vendor: "CyberSec Ltd",
		Scope: "2026 annual VAPT", StartedOn: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		CompletedOn: &completed, FindingsCritical: 1, FindingsHigh: 2,
		FindingsMedium: 4, FindingsLow: 9, ReportRef: "VAPT-2026-001",
		RetestDue: &retest, PencomReportedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.SaveVAPT(ctx, vDone); err != nil {
		t.Fatal(err)
	}

	// LoadAll (the Restore contract) returns everything, typed.
	res, err := repo.LoadAll(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DPOs) != 1 || res.DPOs[0].Active {
		t.Fatalf("DPOs = %+v", res.DPOs)
	}
	if len(res.DPIAs) != 1 || res.DPIAs[0].Status != dataprotection.DPIAApproved ||
		res.DPIAs[0].ApprovedAt == nil || res.DPIAs[0].Risk != dataprotection.RiskHigh {
		t.Fatalf("DPIAs = %+v", res.DPIAs)
	}
	if len(res.Processors) != 1 || res.Processors[0].Vendor != "Termii" {
		t.Fatalf("Processors = %+v", res.Processors)
	}
	if len(res.AuditReturns) != 1 || !res.AuditReturns[0].Submitted ||
		res.AuditReturns[0].SubmittedAt == nil || res.AuditReturns[0].Ref != "NDPC-AR-2027-0042" {
		t.Fatalf("AuditReturns = %+v", res.AuditReturns)
	}
	if len(res.Breaches) != 1 || res.Breaches[0].Status != dataprotection.BreachClosed ||
		res.Breaches[0].NDPCNotifiedAt == nil || res.Breaches[0].SubjectsNotifiedAt == nil ||
		res.Breaches[0].AffectedCount != 412 {
		t.Fatalf("Breaches = %+v", res.Breaches)
	}
	if len(res.VAPT) != 2 {
		t.Fatalf("VAPT = %+v", res.VAPT)
	}
	var gotOpen, gotDone *dataprotection.VAPTEngagement
	for i := range res.VAPT {
		switch res.VAPT[i].ID {
		case "vapt-000001":
			gotOpen = &res.VAPT[i]
		case "vapt-000002":
			gotDone = &res.VAPT[i]
		}
	}
	if gotOpen == nil || gotOpen.CompletedOn != nil {
		t.Fatalf("running engagement = %+v", gotOpen)
	}
	if gotDone == nil || gotDone.CompletedOn == nil || gotDone.PencomReportedAt == nil ||
		gotDone.RetestDue == nil || gotDone.FindingsTotal() != 16 {
		t.Fatalf("completed engagement = %+v", gotDone)
	}

	// Tenant isolation: another tenant loads nothing.
	res2, err := repo.LoadAll(ctx, tenant+"-other")
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.DPOs)+len(res2.DPIAs)+len(res2.Processors)+len(res2.AuditReturns)+len(res2.Breaches)+len(res2.VAPT) != 0 {
		t.Fatalf("cross-tenant leak: %+v", res2)
	}
}

// TestDPRepoOneActiveDPO proves the partial unique index: a second ACTIVE
// DPO row for the same tenant is rejected at the database level (the
// engine retires the prior row first; the index is the backstop).
func TestDPRepoOneActiveDPO(t *testing.T) {
	repo, tenant := openDPRepo(t)
	ctx := context.Background()
	now := time.Now().UTC()
	mk := func(id string, active bool) dataprotection.DPO {
		return dataprotection.DPO{
			TenantID: tenant, ID: id, Name: "DPO " + id, Email: id + "@pfa.ng",
			AppointedAt: now, Active: active, CreatedAt: now, UpdatedAt: now,
		}
	}
	if err := repo.SaveDPO(ctx, mk("dpo-000001", true)); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveDPO(ctx, mk("dpo-000002", true)); err == nil {
		t.Fatal("second ACTIVE DPO must violate the partial unique index")
	}
	// Retired rows do not collide.
	if err := repo.SaveDPO(ctx, mk("dpo-000002", false)); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveDPO(ctx, mk("dpo-000003", false)); err != nil {
		t.Fatal(err)
	}
}

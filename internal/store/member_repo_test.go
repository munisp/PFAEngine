package store

// Wave 6 member-registry persistence: Postgres round-trip for
// MemberRepo and a simulated member-svc restart (write-through registry ->
// fresh registry -> Restore -> identical state, durable PIN lifecycle,
// nominee evidence preserved). Live-DB coverage is gated on
// TEST_DATABASE_URL with db/migrations applied (0001_init.sql).

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/member"
)

func openMemberRepo(t *testing.T) (*MemberRepo, string) {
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
	tenant := "mem-repo-" + time.Now().Format("20060102150405.000000000")
	// person.id / rsa_account.id / nominee.id are GLOBAL primary keys while
	// the tests mint deterministic IDs (prs-1, rsa-2, ...): residue from a
	// previous run under a different test tenant would hijack the upsert
	// (ON CONFLICT (id) keeps the original tenant_id). Wipe prior test
	// rows — scoped to the mem-repo- test-tenant prefix, never real data.
	for _, q := range []string{
		`DELETE FROM rsa_employment WHERE tenant_id LIKE 'mem-repo-%'`,
		`DELETE FROM nominee WHERE tenant_id LIKE 'mem-repo-%'`,
		`DELETE FROM rsa_account WHERE tenant_id LIKE 'mem-repo-%'`,
		`DELETE FROM person WHERE tenant_id LIKE 'mem-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewMemberRepo(db), tenant
}

func TestMemberRepoNilSafe(t *testing.T) {
	var repo *MemberRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SavePerson(ctx, member.Person{ID: "prs-1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRSA(ctx, member.RSA{ID: "rsa-1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveNominee(ctx, "t", "rsa-1", member.Nominee{ID: "nom-1"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveEmployment(ctx, "t", "rsa-1", member.Employment{ID: "emp-1"}); err != nil {
		t.Fatal(err)
	}
	persons, err := repo.LoadPersons(ctx, "t")
	if err != nil || persons != nil {
		t.Fatalf("nil LoadPersons = %v, %v", persons, err)
	}
	rsas, err := repo.LoadRSAs(ctx, "t")
	if err != nil || rsas != nil {
		t.Fatalf("nil LoadRSAs = %v, %v", rsas, err)
	}
	noms, err := repo.LoadNominees(ctx, "t")
	if err != nil || noms != nil {
		t.Fatalf("nil LoadNominees = %v, %v", noms, err)
	}
	emps, err := repo.LoadEmployments(ctx, "t")
	if err != nil || emps != nil {
		t.Fatalf("nil LoadEmployments = %v, %v", emps, err)
	}
}

func TestMemberRepoRoundTrip(t *testing.T) {
	repo, tenant := openMemberRepo(t)
	ctx := context.Background()

	p := member.Person{
		ID: "prs-1", TenantID: tenant, FullName: "Adaeze Okafor",
		DOB: "1980-04-12", Phone: "+2348012345678", Email: "ada@example.com",
		Category: member.CatProspective, CreatedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	if err := repo.SavePerson(ctx, p); err != nil {
		t.Fatal(err)
	}
	// Category transition (SCM-03) persists on re-save.
	p.Category = member.CatActive
	if err := repo.SavePerson(ctx, p); err != nil {
		t.Fatal(err)
	}

	rsa := member.RSA{
		ID: "rsa-1", TenantID: tenant, PersonID: p.ID, FundID: "FUND1",
		SchemeID: "SCHEME1", Status: "ACTIVE", PINStatus: member.PINRequested,
		OpenedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	if err := repo.SaveRSA(ctx, rsa); err != nil {
		t.Fatal(err)
	}
	// PIN lifecycle: REQUESTED -> FAILED -> ISSUED (PenCom re-processing).
	rsa.PINStatus = member.PINFailed
	if err := repo.SaveRSA(ctx, rsa); err != nil {
		t.Fatal(err)
	}
	rsa.PIN, rsa.PINStatus = "PEN700001", member.PINIssued
	if err := repo.SaveRSA(ctx, rsa); err != nil {
		t.Fatal(err)
	}
	// Upsert is idempotent.
	if err := repo.SaveRSA(ctx, rsa); err != nil {
		t.Fatal(err)
	}

	n := member.Nominee{ID: "nom-1", Name: "Chidi Okafor", Relationship: "SPOUSE", SharePercent: 100, EvidenceRef: "ev-1001"}
	if err := repo.SaveNominee(ctx, tenant, rsa.ID, n); err != nil {
		t.Fatal(err)
	}

	// Employment history: a closed prior employment, then the current one
	// (open-ended — empty To maps to NULL), then the current one is
	// end-dated on an employer change (upsert on the same ID).
	closed := member.Employment{ID: "emp-1", EmployerID: "emp-alpha", From: "2019-01-01", To: "2023-06-30"}
	if err := repo.SaveEmployment(ctx, tenant, rsa.ID, closed); err != nil {
		t.Fatal(err)
	}
	current := member.Employment{ID: "emp-2", EmployerID: "emp-beta", From: "2023-07-01"}
	if err := repo.SaveEmployment(ctx, tenant, rsa.ID, current); err != nil {
		t.Fatal(err)
	}
	current.To = "2025-12-31"
	if err := repo.SaveEmployment(ctx, tenant, rsa.ID, current); err != nil {
		t.Fatal(err)
	}

	persons, err := repo.LoadPersons(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(persons) != 1 || persons[0].ID != p.ID || persons[0].Category != member.CatActive ||
		persons[0].DOB != "1980-04-12" || persons[0].Phone != p.Phone {
		t.Fatalf("persons: %+v", persons)
	}
	rsas, err := repo.LoadRSAs(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rsas) != 1 || rsas[0].PIN != "PEN700001" || rsas[0].PINStatus != member.PINIssued ||
		rsas[0].SchemeID != "SCHEME1" || rsas[0].Status != "ACTIVE" {
		t.Fatalf("rsas: %+v", rsas)
	}
	noms, err := repo.LoadNominees(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 1 || noms[0].RSAID != rsa.ID || noms[0].Nominee.EvidenceRef != "ev-1001" ||
		noms[0].Nominee.SharePercent != 100 {
		t.Fatalf("nominees: %+v", noms)
	}
	emps, err := repo.LoadEmployments(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	// Chronological order: the closed row first, then the end-dated one.
	if len(emps) != 2 || emps[0].RSAID != rsa.ID || emps[1].RSAID != rsa.ID {
		t.Fatalf("employments: %+v", emps)
	}
	if emps[0].Employment != closed {
		t.Fatalf("closed employment = %+v, want %+v", emps[0].Employment, closed)
	}
	if emps[1].Employment != current {
		t.Fatalf("end-dated employment = %+v, want %+v", emps[1].Employment, current)
	}

	// Tenant isolation: another tenant sees nothing.
	other, err := repo.LoadPersons(ctx, tenant+"-x")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("cross-tenant leak: %+v", other)
	}
}

// TestMemberRepoRestart simulates a member-svc restart: registry A writes
// through; a fresh registry B rehydrates from the same repo and must hold
// identical durable state; rehydrated ISSUED PINs still reject duplicates.
func TestMemberRepoRestart(t *testing.T) {
	repo, tenant := openMemberRepo(t)
	ctx := context.Background()

	a := member.NewRegistry()
	a.SetRepo(repo)
	p := a.CreatePerson(tenant, "Adaeze Okafor", "1980-04-12", "+234801", "ada@example.com")
	rsa, err := a.OpenRSA(tenant, p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.AckPIN(rsa.ID, "PEN700002"); err != nil {
		t.Fatal(err)
	}
	if err := a.AddNominee(rsa.ID, member.Nominee{
		Name: "Chidi Okafor", Relationship: "SPOUSE", SharePercent: 100, EvidenceRef: "ev-2001",
	}); err != nil {
		t.Fatal(err)
	}
	// Employment history: one closed prior employment and the current one
	// (open-ended — To stays empty and must round-trip as NULL).
	if err := a.AddEmployment(rsa.ID, member.Employment{
		EmployerID: "emp-alpha", From: "2019-01-01", To: "2023-06-30",
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.AddEmployment(rsa.ID, member.Employment{
		EmployerID: "emp-beta", From: "2023-07-01",
	}); err != nil {
		t.Fatal(err)
	}
	wantHist, _ := a.GetRSA(rsa.ID)
	failed, err := a.OpenRSA(tenant, p.ID, "FUND2", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.FailPIN(failed.ID, "NIN mismatch"); err != nil {
		t.Fatal(err)
	}

	// Simulated restart.
	b := member.NewRegistry()
	b.SetRepo(repo)
	if err := b.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}

	gotP, ok := b.Person(p.ID)
	if !ok || gotP.Category != member.CatActive || gotP.FullName != "Adaeze Okafor" || gotP.DOB != "1980-04-12" {
		t.Fatalf("restored person: %+v ok=%v", gotP, ok)
	}
	gotRSA, ok := b.RSAByPIN("PEN700002")
	if !ok || gotRSA.ID != rsa.ID || gotRSA.PINStatus != member.PINIssued {
		t.Fatalf("restored pin: %+v ok=%v", gotRSA, ok)
	}
	if len(gotRSA.Nominees) != 1 || gotRSA.Nominees[0].EvidenceRef != "ev-2001" {
		t.Fatalf("nominee evidence not preserved: %+v", gotRSA.Nominees)
	}
	// The employment history rehydrates identically (IDs, chronology, and
	// the open-ended current employment with an empty To).
	if len(gotRSA.Employment) != 2 || gotRSA.Employment[0] != wantHist.Employment[0] ||
		gotRSA.Employment[1] != wantHist.Employment[1] || gotRSA.Employment[1].To != "" {
		t.Fatalf("employment history not preserved: got %+v want %+v", gotRSA.Employment, wantHist.Employment)
	}
	// Post-restart employer change: the registry sequence was bumped past
	// the restored emp- IDs, so the new record cannot collide.
	if err := b.AddEmployment(rsa.ID, member.Employment{EmployerID: "emp-gamma", From: "2026-01-01"}); err != nil {
		t.Fatal(err)
	}
	after, _ := b.GetRSA(rsa.ID)
	if len(after.Employment) != 3 || after.Employment[2].ID == "" ||
		after.Employment[2].ID == gotRSA.Employment[0].ID || after.Employment[2].ID == gotRSA.Employment[1].ID {
		t.Fatalf("employment ID collision after restart: %+v", after.Employment)
	}
	gotFailed, ok := b.GetRSA(failed.ID)
	if !ok || gotFailed.PINStatus != member.PINFailed {
		t.Fatalf("failed pin not durable: %+v ok=%v", gotFailed, ok)
	}
	// The PenCom flow still works against rehydrated state: the failed RSA
	// can be re-processed, and the issued PIN rejects duplicates.
	if err := b.AckPIN(gotFailed.ID, "PEN700003"); err != nil {
		t.Fatal(err)
	}
	dup, err := b.OpenRSA(tenant, p.ID, "FUND3", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AckPIN(dup.ID, "PEN700003"); !errors.Is(err, member.ErrDuplicatePIN) {
		t.Fatalf("duplicate pin after restart = %v, want ErrDuplicatePIN", err)
	}
	// ... and the new ack is itself durable.
	c := member.NewRegistry()
	c.SetRepo(repo)
	if err := c.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.RSAByPIN("PEN700003"); !ok {
		t.Fatal("post-restart ack not durable")
	}
}

// TestMemberRepoMergeRehome covers the Wave 14 (Track A) RSA-merge
// durability path against the live DB: member.Registry.MergeRSA re-homes
// the duplicate's nominee/employment rows onto the primary (the Save*
// conflict updates re-key rsa_id) and persists the terminal MERGED
// duplicate; a fresh registry Restore then rebuilds the exact post-merge
// state. Unique IDs per run keep the global PKs collision-free.
func TestMemberRepoMergeRehome(t *testing.T) {
	repo, tenant := openMemberRepo(t)
	ctx := context.Background()
	suffix := tenant[len("mem-repo-"):]

	p := member.Person{
		ID: "w14a-prs-" + suffix, TenantID: tenant, FullName: "Adaeze Okafor",
		DOB: "1980-04-12", Phone: "+234801", Email: "ada@example.com",
		Category: member.CatActive, CreatedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	if err := repo.SavePerson(ctx, p); err != nil {
		t.Fatal(err)
	}
	primary := member.RSA{
		ID: "w14a-rsa-p-" + suffix, TenantID: tenant, PersonID: p.ID,
		PIN: "W14AP" + suffix, PINStatus: member.PINIssued, FundID: "FUND1",
		Status: "ACTIVE", OpenedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	dup := member.RSA{
		ID: "w14a-rsa-d-" + suffix, TenantID: tenant, PersonID: p.ID,
		PIN: "W14AD" + suffix, PINStatus: member.PINIssued, FundID: "FUND1",
		Status: "ACTIVE", OpenedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	for _, rsa := range []member.RSA{primary, dup} {
		if err := repo.SaveRSA(ctx, rsa); err != nil {
			t.Fatal(err)
		}
	}
	nom := member.Nominee{ID: "w14a-nom-" + suffix, Name: "Child", Relationship: "CHILD", SharePercent: 40, EvidenceRef: "ev-1"}
	emp := member.Employment{ID: "w14a-emp-" + suffix, EmployerID: "emp-1", From: "2020-01-01"}
	if err := repo.SaveNominee(ctx, tenant, dup.ID, nom); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveEmployment(ctx, tenant, dup.ID, emp); err != nil {
		t.Fatal(err)
	}

	// The merge write-through: re-home the rows onto the primary and
	// persist the duplicate's terminal state (mirrors
	// member.Registry.MergeRSA's repo calls).
	if err := repo.SaveNominee(ctx, tenant, primary.ID, nom); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveEmployment(ctx, tenant, primary.ID, emp); err != nil {
		t.Fatal(err)
	}
	dup.Status = member.StatusMerged
	dup.PINStatus = member.PINMerged
	if err := repo.SaveRSA(ctx, dup); err != nil {
		t.Fatal(err)
	}

	// Durable state: the rows moved (no duplicates left behind) and the
	// duplicate is terminally MERGED.
	noms, err := repo.LoadNominees(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 1 || noms[0].RSAID != primary.ID {
		t.Fatalf("nominees after move = %+v", noms)
	}
	emps, err := repo.LoadEmployments(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(emps) != 1 || emps[0].RSAID != primary.ID {
		t.Fatalf("employments after move = %+v", emps)
	}
	rsas, err := repo.LoadRSAs(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	var gotDup *member.RSA
	for i := range rsas {
		if rsas[i].ID == dup.ID {
			gotDup = &rsas[i]
		}
	}
	if gotDup == nil || gotDup.Status != member.StatusMerged || gotDup.PINStatus != member.PINMerged || gotDup.PIN != dup.PIN {
		t.Fatalf("durable duplicate = %+v", gotDup)
	}

	// Full registry round-trip: Restore rebuilds the post-merge state —
	// associations on the primary, merged duplicate out of the lookups,
	// retired PIN still reserved.
	reg := member.NewRegistry()
	reg.SetRepo(repo)
	if err := reg.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	gotPrimary, ok := reg.GetRSA(primary.ID)
	if !ok || len(gotPrimary.Nominees) != 1 || len(gotPrimary.Employment) != 1 {
		t.Fatalf("restored primary = %+v", gotPrimary)
	}
	if _, ok := reg.RSAByPIN(dup.PIN); ok {
		t.Fatal("restored merged duplicate must not resolve by PIN")
	}
	if got, ok := reg.RSAByPIN(primary.PIN); !ok || got.ID != primary.ID {
		t.Fatal("restored primary must resolve by PIN")
	}
	fresh, err := reg.OpenRSA(tenant, p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.AckPIN(fresh.ID, dup.PIN); !errors.Is(err, member.ErrDuplicatePIN) {
		t.Fatalf("re-issue of merged PIN after restore = %v, want ErrDuplicatePIN", err)
	}
}

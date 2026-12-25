package store

// Wave 13 (Track B): child-RSA durability — the guardian linkage
// (is_child, guardian_person_id, guardian_relationship,
// guardian_consent_ref from db/migrations/0027_child_rsa.sql) round-trips
// through SaveRSA/LoadRSAs and survives a simulated member-svc restart
// (DB-wins Restore). Live-DB coverage is gated on TEST_DATABASE_URL with
// migrations applied.

import (
	"context"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/member"
)

func TestMemberRepoChildRSARoundTrip(t *testing.T) {
	repo, tenant := openMemberRepo(t)
	ctx := context.Background()

	a := member.NewRegistry()
	a.SetRepo(repo)
	g := a.CreatePerson(tenant, "Guardian Adult", "1985-06-15", "+234801", "guardian@example.com")
	if err := a.SetCategory(g.ID, member.CatActive); err != nil {
		t.Fatal(err)
	}
	dob := time.Now().UTC().AddDate(-10, 0, 0).Format("2006-01-02")
	child, rsa, err := a.OpenChildRSA(tenant, member.ChildRSAInput{
		GuardianID: g.ID, ChildName: "Child Minor", DOB: dob,
		FundID: "FUND_II", Relationship: "parent", ConsentRef: "consent-42",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulated restart: a fresh registry rehydrates DB-wins.
	b := member.NewRegistry()
	b.SetRepo(repo)
	if err := b.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	got, ok := b.GetRSA(rsa.ID)
	if !ok {
		t.Fatal("child RSA not restored")
	}
	if !got.Child || got.GuardianPersonID != g.ID ||
		got.GuardianRelationship != "parent" || got.GuardianConsentRef != "consent-42" {
		t.Fatalf("restored child RSA: %+v", got)
	}
	if kids := b.ChildrenByGuardian(g.ID); len(kids) != 1 || kids[0].ID != rsa.ID {
		t.Fatalf("restored guardian children: %+v", kids)
	}
	// The under-18 withdrawal gate survives the restart too.
	blocked, err := b.WithdrawalBlocked(child.ID, time.Now().UTC())
	if err != nil || !blocked {
		t.Fatalf("restored child RSA must stay withdrawal-blocked: %v %v", blocked, err)
	}
	// A regular RSA on the same tenant reads back with the zero linkage.
	reg, err := b.OpenRSA(tenant, g.ID, "FUND_I", "", true)
	if err != nil {
		t.Fatal(err)
	}
	c := member.NewRegistry()
	c.SetRepo(repo)
	if err := c.Restore(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	regGot, ok := c.GetRSA(reg.ID)
	if !ok {
		t.Fatal("regular RSA not restored")
	}
	if regGot.Child || regGot.GuardianPersonID != "" || regGot.GuardianConsentRef != "" {
		t.Fatalf("regular RSA must carry no guardian linkage: %+v", regGot)
	}
}

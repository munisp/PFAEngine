package member

// Wave 13 (Track B): child RSA validations — guardian must be an ACTIVE
// adult, child must be under 18 (fail-closed on missing DOBs), consent
// reference required, and withdrawals blocked until 18.

import (
	"errors"
	"testing"
	"time"
)

// childGuardian seeds an ACTIVE adult guardian (DOB 1985) and returns
// the registry + guardian.
func childGuardian(t *testing.T) (*Registry, *Person) {
	t.Helper()
	r := NewRegistry()
	g := r.CreatePerson("t1", "Guardian Adult", "1985-06-15", "+2348000000001", "guardian@example.com")
	if err := r.SetCategory(g.ID, CatActive); err != nil {
		t.Fatal(err)
	}
	return r, g
}

func childDOB() string {
	// 10 years old at opening, whatever the wall clock.
	return time.Now().UTC().AddDate(-10, 0, 0).Format("2006-01-02")
}

func TestOpenChildRSAHappyPath(t *testing.T) {
	r, g := childGuardian(t)
	child, rsa, err := r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "Child Minor", DOB: childDOB(),
		FundID: "FUND_II", Relationship: "parent", ConsentRef: "consent-7",
	})
	if err != nil {
		t.Fatal(err)
	}
	if child.Category != CatActive || child.DOB == "" {
		t.Fatalf("child person: %+v", child)
	}
	if !rsa.Child || rsa.GuardianPersonID != g.ID ||
		rsa.GuardianRelationship != "parent" || rsa.GuardianConsentRef != "consent-7" {
		t.Fatalf("child RSA linkage: %+v", rsa)
	}
	if rsa.PINStatus != PINRequested || rsa.Status != "ACTIVE" {
		t.Fatalf("child RSA state: %+v", rsa)
	}
	// Guardian listing returns exactly this RSA.
	kids := r.ChildrenByGuardian(g.ID)
	if len(kids) != 1 || kids[0].ID != rsa.ID {
		t.Fatalf("guardian children: %+v", kids)
	}
}

func TestOpenChildRSAMinorGuardianRejected(t *testing.T) {
	r := NewRegistry()
	// Guardian is 16: adulthood not proven -> fail closed.
	g := r.CreatePerson("t1", "Teen", time.Now().UTC().AddDate(-16, 0, 0).Format("2006-01-02"), "", "")
	if err := r.SetCategory(g.ID, CatActive); err != nil {
		t.Fatal(err)
	}
	_, _, err := r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "Baby", DOB: childDOB(),
		Relationship: "parent", ConsentRef: "c1",
	})
	if !errors.Is(err, ErrGuardianNotAdult) {
		t.Fatalf("expected ErrGuardianNotAdult, got %v", err)
	}
}

func TestOpenChildRSAGuardianNotActive(t *testing.T) {
	r := NewRegistry()
	g := r.CreatePerson("t1", "Prospect", "1985-06-15", "", "") // PROSPECTIVE
	_, _, err := r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "Baby", DOB: childDOB(),
		Relationship: "parent", ConsentRef: "c1",
	})
	if !errors.Is(err, ErrGuardianNotActive) {
		t.Fatalf("expected ErrGuardianNotActive, got %v", err)
	}
	if _, _, err := r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: "prs-999", ChildName: "Baby", DOB: childDOB(),
		Relationship: "parent", ConsentRef: "c1",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestOpenChildRSAMissingDOBFailsClosed(t *testing.T) {
	r, g := childGuardian(t)
	// Child DOB missing: cannot prove under-18 -> fail closed.
	_, _, err := r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "NoDOB", DOB: "",
		Relationship: "parent", ConsentRef: "c1",
	})
	if !errors.Is(err, ErrChildNotMinor) {
		t.Fatalf("expected ErrChildNotMinor, got %v", err)
	}
	// Guardian DOB missing: adulthood unprovable -> fail closed.
	g.DOB = ""
	_, _, err = r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "Baby", DOB: childDOB(),
		Relationship: "parent", ConsentRef: "c1",
	})
	if !errors.Is(err, ErrGuardianNotAdult) {
		t.Fatalf("expected ErrGuardianNotAdult, got %v", err)
	}
	// Adult child (18+) must open a regular RSA.
	_, _, err = r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "Adult", DOB: time.Now().UTC().AddDate(-19, 0, 0).Format("2006-01-02"),
		Relationship: "parent", ConsentRef: "c1",
	})
	if !errors.Is(err, ErrChildNotMinor) {
		t.Fatalf("expected ErrChildNotMinor for adult, got %v", err)
	}
}

func TestOpenChildRSAConsentAndRelationshipRequired(t *testing.T) {
	r, g := childGuardian(t)
	base := ChildRSAInput{
		GuardianID: g.ID, ChildName: "Baby", DOB: childDOB(),
		Relationship: "parent", ConsentRef: "c1",
	}
	noConsent := base
	noConsent.ConsentRef = ""
	if _, _, err := r.OpenChildRSA("t1", noConsent); !errors.Is(err, ErrConsentRequired) {
		t.Fatalf("expected ErrConsentRequired, got %v", err)
	}
	noRel := base
	noRel.Relationship = ""
	if _, _, err := r.OpenChildRSA("t1", noRel); !errors.Is(err, ErrRelationshipRequired) {
		t.Fatalf("expected ErrRelationshipRequired, got %v", err)
	}
}

func TestWithdrawalBlockedUntil18(t *testing.T) {
	r, g := childGuardian(t)
	child, rsa, err := r.OpenChildRSA("t1", ChildRSAInput{
		GuardianID: g.ID, ChildName: "Child Minor", DOB: childDOB(),
		Relationship: "parent", ConsentRef: "c1",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	blocked, err := r.WithdrawalBlocked(child.ID, now)
	if err != nil || !blocked {
		t.Fatalf("child RSA must be withdrawal-blocked at 10: %v %v", blocked, err)
	}
	// At 18 the block lifts.
	blocked, err = r.WithdrawalBlocked(child.ID, now.AddDate(8, 0, 1))
	if err != nil || blocked {
		t.Fatalf("block must lift at 18: %v %v", blocked, err)
	}
	// Fail closed: wipe the DOB and even past 18 the RSA stays blocked.
	p, _ := r.Person(child.ID)
	p.DOB = ""
	blocked, err = r.WithdrawalBlocked(child.ID, now.AddDate(20, 0, 0))
	if err != nil || !blocked {
		t.Fatalf("missing DOB must stay blocked (fail-closed): %v %v", blocked, err)
	}
	// Non-child RSA is never blocked by this gate.
	if _, err := r.OpenRSA("t1", g.ID, "FUND_II", "", true); err != nil {
		t.Fatal(err)
	}
	blocked, err = r.WithdrawalBlocked(g.ID, now)
	if err != nil || blocked {
		t.Fatalf("adult RSA must not be blocked: %v %v", blocked, err)
	}
	_ = rsa
}

func TestAgeYearsBoundaries(t *testing.T) {
	asOf := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	// Birthday not yet reached this year.
	if age, err := AgeYears("2008-03-11", asOf); err != nil || age != 17 {
		t.Fatalf("age: %d %v", age, err)
	}
	// Birthday today: turns 18.
	if age, err := AgeYears("2008-03-10", asOf); err != nil || age != 18 {
		t.Fatalf("age: %d %v", age, err)
	}
	// Missing/invalid DOB errors.
	if _, err := AgeYears("", asOf); err == nil {
		t.Fatal("empty DOB must error")
	}
	if _, err := AgeYears("10-03-2008", asOf); err == nil {
		t.Fatal("bad DOB must error")
	}
}

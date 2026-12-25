package member

// Wave 14 (Track A): engine-level RSA merge tests — same-person guard,
// association moves, terminal duplicate, lookup exclusion, idempotent
// replay, and the Restore round-trip (DB-wins rehydration preserves the
// exact post-merge state). Uses the fakeRepo from persist_test.go.

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

// mergedFixture builds a registry with one person holding two ACTIVE,
// PIN-issued RSAs (PEN-PRIMARY with a 60% nominee, PEN-DUP with a 40%
// nominee and one employment record) plus a second person with a third
// RSA (PEN-OTHER) for the cross-person guard.
func mergedFixture(t *testing.T, repo Repo) (*Registry, *RSA, *RSA, *RSA) {
	t.Helper()
	r := NewRegistry()
	if repo != nil {
		r.SetRepo(repo)
	}
	p1 := r.CreatePerson("t1", "Adaeze Okafor", "1980-04-12", "+234801", "ada@example.com")
	p2 := r.CreatePerson("t1", "Bala Musa", "1975-01-01", "+234802", "bala@example.com")
	primary, err := r.OpenRSA("t1", p1.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := r.OpenRSA("t1", p1.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.OpenRSA("t1", p2.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	for rsaID, pin := range map[string]string{primary.ID: "PEN-PRIMARY", dup.ID: "PEN-DUP", other.ID: "PEN-OTHER"} {
		if err := r.AckPIN(rsaID, pin); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.AddNominee(primary.ID, Nominee{Name: "Spouse", Relationship: "SPOUSE", SharePercent: 60, EvidenceRef: "ev-1"}); err != nil {
		t.Fatal(err)
	}
	if err := r.AddNominee(dup.ID, Nominee{Name: "Child", Relationship: "CHILD", SharePercent: 40, EvidenceRef: "ev-2"}); err != nil {
		t.Fatal(err)
	}
	if err := r.AddEmployment(dup.ID, Employment{EmployerID: "emp-1", From: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
	return r, primary, dup, other
}

func TestMergeRSA(t *testing.T) {
	r, primary, dup, other := mergedFixture(t, nil)

	// Cross-person guard (PenCom: same contributor only).
	if err := r.MergeRSA("t1", "PEN-OTHER", "PEN-DUP"); !errors.Is(err, ErrCrossPersonMerge) {
		t.Fatalf("cross-person err = %v", err)
	}
	// Unknown RSA fails closed.
	if err := r.MergeRSA("t1", "PEN-PRIMARY", "PEN-NOPE"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown duplicate err = %v", err)
	}
	// Tenant isolation.
	if err := r.MergeRSA("t2", "PEN-PRIMARY", "PEN-DUP"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant err = %v", err)
	}

	if err := r.MergeRSA("t1", "PEN-PRIMARY", "PEN-DUP"); err != nil {
		t.Fatal(err)
	}
	got, _ := r.GetRSA(primary.ID)
	if len(got.Nominees) != 2 || len(got.Employment) != 1 {
		t.Fatalf("primary associations = %+v nominees, %+v employment", got.Nominees, got.Employment)
	}
	if got.Status != "ACTIVE" {
		t.Fatalf("primary status = %s", got.Status)
	}
	d, _ := r.GetRSA(dup.ID)
	if d.Status != StatusMerged || d.PINStatus != PINMerged {
		t.Fatalf("duplicate = %+v", d)
	}
	if len(d.Nominees) != 0 || len(d.Employment) != 0 {
		t.Fatalf("duplicate kept associations: %+v", d)
	}
	if d.PIN != "PEN-DUP" {
		t.Fatalf("duplicate PIN not retained for audit: %q", d.PIN)
	}
	// Lookups exclude the merged duplicate.
	if _, ok := r.RSAByPIN("PEN-DUP"); ok {
		t.Fatal("merged duplicate must not resolve by PIN")
	}
	if got, ok := r.RSAByPIN("PEN-PRIMARY"); !ok || got.ID != primary.ID {
		t.Fatal("primary must still resolve by PIN")
	}
	if got, ok := r.RSAByPerson(dup.PersonID); !ok || got.ID != primary.ID {
		t.Fatalf("RSAByPerson = %+v, %v", got, ok)
	}
	// The retired PIN stays reserved: it cannot be re-issued to a new RSA.
	fresh, err := r.OpenRSA("t1", other.PersonID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AckPIN(fresh.ID, "PEN-DUP"); !errors.Is(err, ErrDuplicatePIN) {
		t.Fatalf("re-issue of merged PIN err = %v", err)
	}
	// Idempotent replay: re-merging the merged duplicate is a no-op.
	if err := r.MergeRSA("t1", "PEN-PRIMARY", "PEN-DUP"); err != nil {
		t.Fatalf("replay err = %v", err)
	}
	// A merged duplicate can never be the primary.
	if err := r.MergeRSA("t1", "PEN-DUP", "PEN-OTHER"); !errors.Is(err, ErrRSANotActive) {
		t.Fatalf("merged-as-primary err = %v", err)
	}
}

func TestMergeRSANotActive(t *testing.T) {
	r, _, dup, _ := mergedFixture(t, nil)
	// Suspend the duplicate: merge is rejected (staff remediation first).
	d, _ := r.GetRSA(dup.ID)
	d.Status = "SUSPENDED"
	if err := r.MergeRSA("t1", "PEN-PRIMARY", "PEN-DUP"); !errors.Is(err, ErrRSANotActive) {
		t.Fatalf("suspended duplicate err = %v", err)
	}
}

func TestMergeRSANomineeOverflow(t *testing.T) {
	r := NewRegistry()
	p := r.CreatePerson("t1", "Adaeze Okafor", "1980-04-12", "+234801", "ada@example.com")
	a, _ := r.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	b, _ := r.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	r.AckPIN(a.ID, "PEN-A")
	r.AckPIN(b.ID, "PEN-B")
	r.AddNominee(a.ID, Nominee{Name: "X", Relationship: "SPOUSE", SharePercent: 80, EvidenceRef: "e1"})
	r.AddNominee(b.ID, Nominee{Name: "Y", Relationship: "CHILD", SharePercent: 40, EvidenceRef: "e2"})
	if err := r.MergeRSA("t1", "PEN-A", "PEN-B"); !errors.Is(err, ErrNomineeSharesOverflow) {
		t.Fatalf("overflow err = %v", err)
	}
	// Fail-closed: nothing moved, both RSAs still ACTIVE.
	got, _ := r.GetRSA(a.ID)
	if len(got.Nominees) != 1 || got.Status != "ACTIVE" {
		t.Fatalf("primary mutated on overflow: %+v", got)
	}
	if d, _ := r.GetRSA(b.ID); d.Status != "ACTIVE" || len(d.Nominees) != 1 {
		t.Fatalf("duplicate mutated on overflow: %+v", d)
	}
}

// TestMergeRSAWriteThroughAndRestore: the merge writes the moved rows and
// the terminal duplicate through to the repo, and a fresh registry
// Restore rebuilds the exact post-merge state (DB wins).
func TestMergeRSAWriteThroughAndRestore(t *testing.T) {
	repo := newFakeRepo()
	bus := events.NewBus()
	var merged []events.Envelope
	bus.Subscribe(events.TopicRSAMerged, func(e events.Envelope) { merged = append(merged, e) })

	r1, primary, dup, _ := mergedFixture(t, repo)
	r1.SetBus(bus)
	if err := r1.MergeRSA("t1", "PEN-PRIMARY", "PEN-DUP"); err != nil {
		t.Fatal(err)
	}
	// The duplicate's terminal state was written through.
	saved := repo.rsas[dup.ID]
	if saved.Status != StatusMerged || saved.PINStatus != PINMerged {
		t.Fatalf("saved duplicate = %+v", saved)
	}
	// Moved rows re-homed onto the primary in the durable store.
	for _, rec := range repo.nominees {
		if rec.RSAID != primary.ID {
			t.Fatalf("nominee %s still on %s", rec.Nominee.ID, rec.RSAID)
		}
	}
	for _, rec := range repo.employments {
		if rec.RSAID != primary.ID {
			t.Fatalf("employment %s still on %s", rec.Employment.ID, rec.RSAID)
		}
	}
	if len(merged) != 1 {
		t.Fatalf("rsa.merged events = %d", len(merged))
	}

	// Restore into a fresh registry: the post-merge state round-trips.
	r2 := NewRegistry()
	r2.SetRepo(repo)
	if err := r2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	p, ok := r2.GetRSA(primary.ID)
	if !ok || len(p.Nominees) != 2 || len(p.Employment) != 1 || p.Status != "ACTIVE" {
		t.Fatalf("restored primary = %+v", p)
	}
	d, ok := r2.GetRSA(dup.ID)
	if !ok || d.Status != StatusMerged || d.PINStatus != PINMerged || len(d.Nominees) != 0 {
		t.Fatalf("restored duplicate = %+v", d)
	}
	if _, ok := r2.RSAByPIN("PEN-DUP"); ok {
		t.Fatal("restored merged duplicate must not resolve by PIN")
	}
	if got, ok := r2.RSAByPIN("PEN-PRIMARY"); !ok || got.ID != primary.ID {
		t.Fatal("restored primary must resolve by PIN")
	}
	if got, ok := r2.RSAByPerson(dup.PersonID); !ok || got.ID != primary.ID {
		t.Fatalf("restored RSAByPerson = %+v, %v", got, ok)
	}
	// The retired PIN stays reserved across the restart too.
	other, _ := r2.OpenRSA("t1", dup.PersonID, "FUND1", "SCHEME1", true)
	if err := r2.AckPIN(other.ID, "PEN-DUP"); !errors.Is(err, ErrDuplicatePIN) {
		t.Fatalf("restored re-issue of merged PIN err = %v", err)
	}
	// Restore never republishes.
	if len(merged) != 1 {
		t.Fatalf("restore republished: rsa.merged events = %d", len(merged))
	}
}

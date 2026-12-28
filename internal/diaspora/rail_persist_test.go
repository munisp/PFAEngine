package diaspora

// Wave 33 Track 4: AttachRepo write-through + Restore (DB-wins) coverage
// with an in-memory fake RailRepo; OnError reporting on repo failure.

import (
	"context"
	"errors"
	"testing"
)

type fakeRailRepo struct {
	sponsors    []Sponsor
	links       []Link
	remittances []Remittance
	schedules   []Schedule
	fail        bool
}

func (f *fakeRailRepo) maybeFail() error {
	if f.fail {
		return errors.New("fake repo down")
	}
	return nil
}

func (f *fakeRailRepo) SaveSponsor(_ context.Context, s Sponsor) error {
	if err := f.maybeFail(); err != nil {
		return err
	}
	f.sponsors = append(f.sponsors, s)
	return nil
}

func (f *fakeRailRepo) LoadSponsors(context.Context, string) ([]Sponsor, error) {
	return f.sponsors, nil
}

func (f *fakeRailRepo) SaveLink(_ context.Context, l Link) error {
	if err := f.maybeFail(); err != nil {
		return err
	}
	f.links = append(f.links, l)
	return nil
}

func (f *fakeRailRepo) LoadLinks(context.Context, string) ([]Link, error) { return f.links, nil }

func (f *fakeRailRepo) SaveRemittance(_ context.Context, rem Remittance) error {
	if err := f.maybeFail(); err != nil {
		return err
	}
	for i := range f.remittances {
		if f.remittances[i].ID == rem.ID {
			f.remittances[i] = rem
			return nil
		}
	}
	f.remittances = append(f.remittances, rem)
	return nil
}

func (f *fakeRailRepo) LoadRemittances(context.Context, string) ([]Remittance, error) {
	return f.remittances, nil
}

func (f *fakeRailRepo) SaveSchedule(_ context.Context, sc Schedule) error {
	if err := f.maybeFail(); err != nil {
		return err
	}
	f.schedules = append(f.schedules, sc)
	return nil
}

func (f *fakeRailRepo) LoadSchedules(context.Context, string) ([]Schedule, error) {
	return f.schedules, nil
}

func TestRailWriteThroughAndRestore(t *testing.T) {
	repo := &fakeRailRepo{}
	r := NewRail()
	r.SetFXProvider(testStatic(t))
	r.AttachRepo(repo)

	sp, err := r.RegisterSponsor("t1", "Ada", "GB", "ada@x.uk", "doc", railNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.sponsors) != 1 {
		t.Fatalf("write-through sponsors = %d", len(repo.sponsors))
	}
	if _, err := r.ActivateSponsor("t1", sp.ID); err != nil {
		t.Fatal(err)
	}
	l, _ := r.CreateLink("t1", sp.ID, "RSA-1", railNow)
	if _, err := r.GrantConsent("t1", l.ID, railNow); err != nil {
		t.Fatal(err)
	}
	sc, err := r.CreateSchedule("t1", l.ID, "USD", 100_00, "MONTHLY", railNow, railNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.links) != 2 || len(repo.schedules) != 1 {
		t.Fatalf("write-through links=%d schedules=%d", len(repo.links), len(repo.schedules))
	}

	// Restore into a fresh engine: DB state wins, id sequence continues.
	r2 := NewRail()
	r2.AttachRepo(repo)
	if r2.Restored("t1") {
		t.Fatal("restored before Restore")
	}
	if err := r2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !r2.Restored("t1") {
		t.Fatal("not restored after Restore")
	}
	got, ok := r2.Sponsor("t1", sp.ID)
	if !ok || got.Status != SponsorActive {
		t.Fatalf("restored sponsor = %+v", got)
	}
	gl, _ := r2.Link("t1", l.ID)
	if gl.Consent != ConsentGranted {
		t.Fatalf("restored link consent = %s", gl.Consent)
	}
	gs, _ := r2.Schedule("t1", sc.ID)
	if gs.Cadence != "MONTHLY" {
		t.Fatalf("restored schedule = %+v", gs)
	}
	// Post-restore ids never collide with restored ones.
	sp2, err := r2.RegisterSponsor("t1", "Bob", "US", "bob@x.us", "", railNow)
	if err != nil || sp2.ID == sp.ID {
		t.Fatalf("post-restore id = %q (collides with %q)", sp2.ID, sp.ID)
	}
	// Restore is a no-op without a repo.
	if err := NewRail().Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
}

func TestRailWriteThroughFailureReported(t *testing.T) {
	repo := &fakeRailRepo{fail: true}
	r := NewRail()
	r.AttachRepo(repo)
	var reported error
	old := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = old }()
	// Hot path succeeds; the repo failure is reported via OnError.
	sp, err := r.RegisterSponsor("t1", "Ada", "GB", "ada@x.uk", "", railNow)
	if err != nil || sp.ID == "" {
		t.Fatalf("register = %v", err)
	}
	if reported == nil {
		t.Fatal("repo failure not reported via OnError")
	}
}

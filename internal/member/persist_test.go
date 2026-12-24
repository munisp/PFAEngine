package member

// Write-through and boot-rehydration tests using an in-memory fake Repo;
// the Postgres round-trip lives in internal/store/member_repo_test.go.

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

// fakeRepo is an in-memory member.Repo recording every write-through.
type fakeRepo struct {
	persons  map[string]Person
	rsas     map[string]RSA
	nominees []NomineeRecord
	saved    []string // call log: "person:prs-1", "rsa:rsa-2", ...
	failNext error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{persons: map[string]Person{}, rsas: map[string]RSA{}}
}

func (f *fakeRepo) SavePerson(_ context.Context, p Person) error {
	if f.failNext != nil {
		return f.failNext
	}
	f.persons[p.ID] = p
	f.saved = append(f.saved, "person:"+p.ID)
	return nil
}

func (f *fakeRepo) SaveRSA(_ context.Context, rsa RSA) error {
	if f.failNext != nil {
		return f.failNext
	}
	f.rsas[rsa.ID] = rsa
	f.saved = append(f.saved, "rsa:"+rsa.ID)
	return nil
}

func (f *fakeRepo) SaveNominee(_ context.Context, tenantID, rsaID string, n Nominee) error {
	if f.failNext != nil {
		return f.failNext
	}
	for i, rec := range f.nominees {
		if rec.Nominee.ID == n.ID {
			f.nominees[i] = NomineeRecord{RSAID: rsaID, Nominee: n}
			f.saved = append(f.saved, "nominee:"+n.ID)
			return nil
		}
	}
	f.nominees = append(f.nominees, NomineeRecord{RSAID: rsaID, Nominee: n})
	f.saved = append(f.saved, "nominee:"+n.ID)
	return nil
}

func (f *fakeRepo) LoadPersons(_ context.Context, tenantID string) ([]Person, error) {
	var out []Person
	for _, p := range f.persons {
		if p.TenantID == tenantID {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeRepo) LoadRSAs(_ context.Context, tenantID string) ([]RSA, error) {
	var out []RSA
	for _, rsa := range f.rsas {
		if rsa.TenantID == tenantID {
			out = append(out, rsa)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeRepo) LoadNominees(_ context.Context, tenantID string) ([]NomineeRecord, error) {
	var out []NomineeRecord
	for _, rec := range f.nominees {
		if rsa, ok := f.rsas[rec.RSAID]; ok && rsa.TenantID == tenantID {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Nominee.ID < out[j].Nominee.ID })
	return out, nil
}

func TestWriteThroughPersonRSAAndCategory(t *testing.T) {
	repo := newFakeRepo()
	r := NewRegistry()
	r.SetRepo(repo)

	p := r.CreatePerson("t1", "Ada Lovelace", "1985-12-10", "+234801", "ada@example.com")
	if got := repo.persons[p.ID]; got.ID != p.ID || got.Category != CatProspective {
		t.Fatalf("person not written through: %+v", got)
	}
	rsa, err := r.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := repo.rsas[rsa.ID]; got.ID != rsa.ID || got.PINStatus != PINRequested || got.FundID != "FUND1" {
		t.Fatalf("rsa not written through: %+v", got)
	}
	// SCM-03: the PROSPECTIVE -> ACTIVE transition is durable too.
	if got := repo.persons[p.ID]; got.Category != CatActive {
		t.Fatalf("category transition not written through: %+v", got)
	}
	if err := r.SetCategory(p.ID, CatDeferred); err != nil {
		t.Fatal(err)
	}
	if got := repo.persons[p.ID]; got.Category != CatDeferred {
		t.Fatalf("SetCategory not written through: %+v", got)
	}
}

func TestWriteThroughPINLifecycleAndEvents(t *testing.T) {
	repo := newFakeRepo()
	r := NewRegistry()
	bus := &fakeBus{}
	r.SetBus(bus)
	r.SetRepo(repo)
	rsa := openRSA(t, r, "t1")

	if err := r.AckPIN(rsa.ID, "PEN100001"); err != nil {
		t.Fatal(err)
	}
	if got := repo.rsas[rsa.ID]; got.PINStatus != PINIssued || got.PIN != "PEN100001" {
		t.Fatalf("ack not written through: %+v", got)
	}
	// Idempotent replay must not re-save or re-publish.
	n := len(repo.saved)
	if err := r.AckPIN(rsa.ID, "PEN100001"); err != nil {
		t.Fatal(err)
	}
	if len(repo.saved) != n {
		t.Fatal("idempotent ack re-saved")
	}
	if topics := bus.topics(); len(topics) != 1 || topics[0] != events.TopicRSAPINIssued {
		t.Fatalf("events = %v, want exactly one rsa.pin.issued", topics)
	}

	// A second RSA: fail it, then re-fail with a new reason, then ack.
	rsa2 := openRSA(t, r, "t1")
	if err := r.FailPIN(rsa2.ID, "duplicate biometrics"); err != nil {
		t.Fatal(err)
	}
	if got := repo.rsas[rsa2.ID]; got.PINStatus != PINFailed {
		t.Fatalf("fail not written through: %+v", got)
	}
	if err := r.FailPIN(rsa2.ID, "NIN mismatch"); err != nil {
		t.Fatal(err)
	}
	if err := r.AckPIN(rsa2.ID, "PEN100002"); err != nil {
		t.Fatal(err)
	}
	if got := repo.rsas[rsa2.ID]; got.PINStatus != PINIssued || got.PIN != "PEN100002" {
		t.Fatalf("re-processed ack not written through: %+v", got)
	}
	// Events: one issued (rsa) + two failed (rsa2) + one issued (rsa2).
	if got := len(bus.topics()); got != 4 {
		t.Fatalf("events = %d, want 4", got)
	}
}

func TestWriteThroughNominee(t *testing.T) {
	repo := newFakeRepo()
	r := NewRegistry()
	r.SetRepo(repo)
	rsa := openRSA(t, r, "t1")
	n := Nominee{Name: "Chidi Okafor", Relationship: "SPOUSE", SharePercent: 60, EvidenceRef: "ev-001"}
	if err := r.AddNominee(rsa.ID, n); err != nil {
		t.Fatal(err)
	}
	if len(repo.nominees) != 1 {
		t.Fatalf("nominee not written through: %+v", repo.nominees)
	}
	rec := repo.nominees[0]
	if rec.RSAID != rsa.ID || rec.Nominee.ID == "" || rec.Nominee.EvidenceRef != "ev-001" {
		t.Fatalf("nominee record: %+v", rec)
	}
	// The in-memory RSA carries the assigned ID.
	got, _ := r.GetRSA(rsa.ID)
	if len(got.Nominees) != 1 || got.Nominees[0].ID != rec.Nominee.ID {
		t.Fatalf("in-memory nominee: %+v", got.Nominees)
	}
}

func TestNilRepoIsNoOp(t *testing.T) {
	r := NewRegistry() // no SetRepo
	p := r.CreatePerson("t1", "No Repo", "1990-01-01", "", "")
	rsa, err := r.OpenRSA("t1", p.ID, "F", "S", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AckPIN(rsa.ID, "PEN1"); err != nil {
		t.Fatal(err)
	}
	if err := r.Restore(context.Background(), "t1"); err != nil {
		t.Fatalf("Restore without repo: %v", err)
	}
	// State unchanged by the no-op restore.
	if _, ok := r.RSAByPIN("PEN1"); !ok {
		t.Fatal("no-op restore wiped in-memory state")
	}
}

func TestRestoreRebuildsStateAndGuardsPINs(t *testing.T) {
	repo := newFakeRepo()
	src := NewRegistry()
	src.SetRepo(repo)
	p := src.CreatePerson("t1", "Ada Lovelace", "1985-12-10", "+234801", "ada@example.com")
	rsa, err := src.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.AckPIN(rsa.ID, "PEN100001"); err != nil {
		t.Fatal(err)
	}
	if err := src.AddNominee(rsa.ID, Nominee{Name: "Chidi", Relationship: "SPOUSE", SharePercent: 100, EvidenceRef: "ev-1"}); err != nil {
		t.Fatal(err)
	}

	// Simulated restart: fresh registry, same repo, bus attached — Restore
	// must not publish anything.
	dst := NewRegistry()
	bus := &fakeBus{}
	dst.SetBus(bus)
	dst.SetRepo(repo)
	if err := dst.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if len(bus.topics()) != 0 {
		t.Fatalf("restore published events: %v", bus.topics())
	}
	gotP, ok := dst.Person(p.ID)
	if !ok || gotP.Category != CatActive || gotP.FullName != "Ada Lovelace" {
		t.Fatalf("restored person: %+v ok=%v", gotP, ok)
	}
	gotRSA, ok := dst.RSAByPIN("PEN100001")
	if !ok || gotRSA.ID != rsa.ID || gotRSA.PINStatus != PINIssued {
		t.Fatalf("restored rsa by pin: %+v ok=%v", gotRSA, ok)
	}
	if len(gotRSA.Nominees) != 1 || gotRSA.Nominees[0].EvidenceRef != "ev-1" {
		t.Fatalf("restored nominees: %+v", gotRSA.Nominees)
	}
	// Rehydrated ISSUED PINs reject duplicates exactly as before.
	other := dst.CreatePerson("t1", "Other", "1992-02-02", "", "")
	rsa2, err := dst.OpenRSA("t1", other.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.AckPIN(rsa2.ID, "PEN100001"); !errors.Is(err, ErrDuplicatePIN) {
		t.Fatalf("duplicate pin after restore = %v, want ErrDuplicatePIN", err)
	}
	// Idempotent: a second restore leaves identical state, and IDs do not
	// collide (sequence bumped past restored suffixes).
	if err := dst.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	p2 := dst.CreatePerson("t1", "New", "2000-01-01", "", "")
	if _, clash := dst.Person(p2.ID); !clash {
		t.Fatal("new person missing")
	}
	if p2.ID == p.ID || p2.ID == rsa.ID {
		t.Fatalf("ID collision after restore: %s", p2.ID)
	}
	if _, ok := dst.RSAByPIN("PEN100001"); !ok {
		t.Fatal("second restore wiped pin index")
	}
}

func TestRestoreDBWins(t *testing.T) {
	repo := newFakeRepo()
	r := NewRegistry()
	r.SetRepo(repo)
	// Volatile memory-only state for the tenant: dropped on restore.
	repo.failNext = errors.New("db down") // simulate the lost write-through
	ghost := r.CreatePerson("t1", "Ghost", "1999-09-09", "", "")
	volatile, err := r.OpenRSA("t1", ghost.ID, "F", "S", true)
	if err != nil {
		t.Fatal(err)
	}
	repo.failNext = nil
	// Durable row for the same tenant (different person).
	durable := Person{ID: "prs-900", TenantID: "t1", FullName: "Durable", DOB: "1980-01-01", Category: CatPensioner}
	if err := repo.SavePerson(context.Background(), durable); err != nil {
		t.Fatal(err)
	}

	if err := r.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Person(ghost.ID); ok {
		t.Fatal("memory-only person survived restore (DB must win)")
	}
	if _, ok := r.GetRSA(volatile.ID); ok {
		t.Fatal("memory-only RSA survived restore (DB must win)")
	}
	got, ok := r.Person("prs-900")
	if !ok || got.Category != CatPensioner {
		t.Fatalf("durable person not restored: %+v ok=%v", got, ok)
	}
	// Sequence must clear the restored suffix: prs-900 -> next ID > 900.
	p := r.CreatePerson("t1", "After", "2001-01-01", "", "")
	if idSuffix(p.ID) <= 900 {
		t.Fatalf("sequence not bumped past restored IDs: %s", p.ID)
	}
}

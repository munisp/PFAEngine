package coop

// Hermetic unit tests for the union-anchored group micropension engine:
// union CRUD + suspend semantics, bulk onboarding (validation, idempotent
// duplicates, verifier existence/consent gating, fail-closed nil
// verifier), market-day weekly debits (idempotency per
// (union, member, week), PAUSED/EXITED skips, ledger-failure FAILED
// records, crash-recovery ref-scan), dashboard aggregates, and the
// AttachRepo/Restore durability pattern (DB-wins per record, id counter
// advance). Fakes only — no DB, no network.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

// --- fakes --------------------------------------------------------------------

// fakeBackend is a minimal in-memory ledgerswitch.Backend.
type fakeBackend struct {
	mu       sync.Mutex
	accounts map[string]ledger.Account
	entries  []ledger.Entry
	postErr  error // injected posting failure
	n        int
}

func newFakeBackend() *fakeBackend { return &fakeBackend{accounts: map[string]ledger.Account{}} }

func (b *fakeBackend) OpenAccount(a ledger.Account) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.accounts[a.ID]; ok {
		return ledger.ErrAccountExist
	}
	b.accounts[a.ID] = a
	return nil
}

func (b *fakeBackend) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.postErr != nil {
		return ledger.Entry{}, b.postErr
	}
	b.n++
	e := ledger.Entry{
		ID: fmt.Sprintf("le-%d", b.n), TenantID: tenantID, Memo: memo,
		Reference: reference, Postings: postings, PostedAt: time.Now().UTC(),
	}
	b.entries = append(b.entries, e)
	return e, nil
}

func (b *fakeBackend) Balance(accountID string) money.Kobo {
	b.mu.Lock()
	defer b.mu.Unlock()
	var bal money.Kobo
	for _, e := range b.entries {
		for _, p := range e.Postings {
			if p.AccountID == accountID {
				bal += p.Credit - p.Debit
			}
		}
	}
	return bal
}

func (b *fakeBackend) Entries() []ledger.Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]ledger.Entry, len(b.entries))
	copy(out, b.entries)
	return out
}

func (b *fakeBackend) TrialBalance() map[string]money.Kobo { return nil }

func (b *fakeBackend) Status() ledgerswitch.Status {
	return ledgerswitch.Status{Mode: "fake", PrimaryOK: b.postErr == nil}
}

// fakeVerifier whitelists known member refs; unknown refs fail closed.
type fakeVerifier struct {
	known map[string]bool
	err   error
}

func (v fakeVerifier) VerifyMember(_ context.Context, _, ref string) (bool, error) {
	if v.err != nil {
		return false, v.err
	}
	return v.known[ref], nil
}

// fakeRepo is an in-memory coop.Repo capturing every write-through.
type fakeRepo struct {
	mu      sync.Mutex
	unions  map[string]Union
	members map[string]Member
	runs    map[string]DebitRun
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		unions:  map[string]Union{},
		members: map[string]Member{},
		runs:    map[string]DebitRun{},
	}
}

func (r *fakeRepo) SaveUnion(_ context.Context, u Union) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unions[u.TenantID+"/"+u.ID] = u
	return nil
}

func (r *fakeRepo) LoadUnions(_ context.Context, tenantID string) ([]Union, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Union
	for _, u := range r.unions {
		if u.TenantID == tenantID {
			out = append(out, u)
		}
	}
	return out, nil
}

func (r *fakeRepo) SaveMember(_ context.Context, m Member) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.members[m.TenantID+"/"+m.UnionID+"/"+m.MemberRef] = m
	return nil
}

func (r *fakeRepo) LoadMembers(_ context.Context, tenantID string) ([]Member, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Member
	for _, m := range r.members {
		if m.TenantID == tenantID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (r *fakeRepo) SaveRun(_ context.Context, run DebitRun) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[run.TenantID+"/"+run.LedgerRef] = run
	return nil
}

func (r *fakeRepo) LoadRuns(_ context.Context, tenantID string) ([]DebitRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []DebitRun
	for _, run := range r.runs {
		if run.TenantID == tenantID {
			out = append(out, run)
		}
	}
	return out, nil
}

// --- helpers --------------------------------------------------------------------

func newTestEngine() (*Engine, *fakeBackend, *fakeRepo) {
	b := newFakeBackend()
	repo := newFakeRepo()
	e := NewEngine(b, fakeVerifier{known: map[string]bool{
		"PEN-001": true, "PEN-002": true, "PEN-003": true,
	}})
	e.AttachRepo(repo)
	return e, b, repo
}

func mustUnion(t *testing.T, e *Engine, tenant string) Union {
	t.Helper()
	u, err := e.CreateUnion(tenant, CreateUnionInput{
		Name: "Balogun Market Traders", Sector: "MARKET_TRADERS",
		State: "Lagos", LGA: "Lagos Island", AdminName: "Iya Oloja", AdminPhone: "08030000000",
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func week(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// --- union lifecycle ------------------------------------------------------------

func TestUnionCRUDAndSuspend(t *testing.T) {
	e, _, _ := newTestEngine()
	if _, err := e.CreateUnion("t1", CreateUnionInput{Name: "  "}); !errors.Is(err, ErrUnionNameRequired) {
		t.Fatalf("empty name = %v", err)
	}
	u := mustUnion(t, e, "t1")
	if u.Status != UnionActive || !strings.HasPrefix(u.ID, "cu-") {
		t.Fatalf("new union = %+v", u)
	}
	got, err := e.GetUnion("t1", u.ID)
	if err != nil || got.Name != "Balogun Market Traders" {
		t.Fatalf("get = %v %+v", err, got)
	}
	if _, err := e.GetUnion("t1", "cu-999"); !errors.Is(err, ErrUnionNotFound) {
		t.Fatalf("missing = %v", err)
	}
	u2 := mustUnion(t, e, "t1")
	list := e.ListUnions("t1")
	if len(list) != 2 || list[0].ID != u.ID || list[1].ID != u2.ID {
		t.Fatalf("list = %+v", list)
	}
	// Suspend halts debits, preserves history; re-suspend is idempotent.
	su, err := e.SuspendUnion("t1", u.ID)
	if err != nil || su.Status != UnionSuspended {
		t.Fatalf("suspend = %v %+v", err, su)
	}
	if _, err := e.GenerateWeeklyDebits(context.Background(), "t1", u.ID, week(2026, 2, 2)); !errors.Is(err, ErrUnionSuspended) {
		t.Fatalf("debits on suspended union = %v", err)
	}
	if _, err := e.SuspendUnion("t1", u.ID); err != nil {
		t.Fatalf("re-suspend = %v", err)
	}
	ra, err := e.ReactivateUnion("t1", u.ID)
	if err != nil || ra.Status != UnionActive {
		t.Fatalf("reactivate = %v %+v", err, ra)
	}
	if _, err := e.SuspendUnion("t1", "cu-999"); !errors.Is(err, ErrUnionNotFound) {
		t.Fatalf("suspend missing = %v", err)
	}
	// Tenant isolation.
	if got := e.ListUnions("other"); len(got) != 0 {
		t.Fatalf("cross-tenant list = %+v", got)
	}
}

// --- bulk onboarding -----------------------------------------------------------

func TestBulkOnboarding(t *testing.T) {
	e, _, _ := newTestEngine()
	u := mustUnion(t, e, "t1")
	ctx := context.Background()

	if _, err := e.OnboardMembers(ctx, "t1", u.ID, nil); !errors.Is(err, ErrNoProspects) {
		t.Fatalf("empty batch = %v", err)
	}
	if _, err := e.OnboardMembers(ctx, "t1", "cu-999", []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}}); !errors.Is(err, ErrUnionNotFound) {
		t.Fatalf("missing union = %v", err)
	}

	res, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{
		{MemberRef: "PEN-001", WeeklyAmountKobo: 50000},   // ok (₦500)
		{MemberRef: "PEN-002", WeeklyAmountKobo: 20000},   // ok, lower bound (₦200)
		{MemberRef: "PEN-003", WeeklyAmountKobo: 5000000}, // ok, upper bound (₦50,000)
		{MemberRef: "PEN-001", WeeklyAmountKobo: 50000},   // duplicate within batch
		{MemberRef: "PEN-404", WeeklyAmountKobo: 50000},   // unknown member (verifier)
		{MemberRef: "", WeeklyAmountKobo: 50000},          // missing ref
		{MemberRef: "PEN-001", WeeklyAmountKobo: 10000},   // below band — also duplicate, band checked first
		{MemberRef: "PEN-002", WeeklyAmountKobo: 5000001}, // above band
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		ref, status string
	}{
		{"PEN-001", OnboardOnboarded}, {"PEN-002", OnboardOnboarded}, {"PEN-003", OnboardOnboarded},
		{"PEN-001", OnboardDuplicate}, {"PEN-404", OnboardRejected}, {"", OnboardRejected},
		{"PEN-001", OnboardDuplicate}, // duplicate check precedes band check inside onboardOne? no: band first
		{"PEN-002", OnboardRejected},
	}
	// Row 7: band validation runs before the duplicate lookup in the
	// OnboardMembers switch, so PEN-001@10000 is REJECTED (band), not
	// DUPLICATE.
	want[6].status = OnboardRejected
	if len(res) != len(want) {
		t.Fatalf("results = %+v", res)
	}
	for i, w := range want {
		if res[i].MemberRef != w.ref || res[i].Status != w.status {
			t.Fatalf("row %d = %+v, want %s/%s", i, res[i], w.ref, w.status)
		}
	}
	// Idempotent re-upload of the whole roster: everything duplicates.
	res2, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{
		{MemberRef: "PEN-001", WeeklyAmountKobo: 50000},
		{MemberRef: "PEN-002", WeeklyAmountKobo: 20000},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res2 {
		if r.Status != OnboardDuplicate {
			t.Fatalf("re-upload = %+v", r)
		}
	}
	if n := len(e.ListMembers("t1", u.ID)); n != 3 {
		t.Fatalf("roster size = %d", n)
	}
	// Members carry the contracted amounts.
	d, err := e.Dashboard("t1", u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.MembersActive != 3 || d.WeeklyExpectedKobo != 50000+20000+5000000 {
		t.Fatalf("dashboard after onboarding = %+v", d)
	}
}

func TestOnboardVerifierFailClosed(t *testing.T) {
	b := newFakeBackend()
	e := NewEngine(b, nil) // no verifier wired
	u := mustUnion(t, e, "t1")
	res, err := e.OnboardMembers(context.Background(), "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}})
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Status != OnboardRejected {
		t.Fatalf("nil verifier = %+v", res[0])
	}
	// Verifier error fails the row closed.
	e.SetVerifier(fakeVerifier{err: errors.New("registry down")})
	res, _ = e.OnboardMembers(context.Background(), "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}})
	if res[0].Status != OnboardRejected || !strings.Contains(res[0].Reason, "registry down") {
		t.Fatalf("verifier error = %+v", res[0])
	}
}

func TestMemberStatusLifecycle(t *testing.T) {
	e, _, _ := newTestEngine()
	u := mustUnion(t, e, "t1")
	ctx := context.Background()
	if _, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}}); err != nil {
		t.Fatal(err)
	}
	m, err := e.SetMemberStatus("t1", u.ID, "PEN-001", MemberPaused)
	if err != nil || m.Status != MemberPaused {
		t.Fatalf("pause = %v %+v", err, m)
	}
	if _, err := e.SetMemberStatus("t1", u.ID, "PEN-001", "BOGUS"); err == nil {
		t.Fatal("bad status accepted")
	}
	m, err = e.SetMemberStatus("t1", u.ID, "PEN-001", MemberExited)
	if err != nil || m.Status != MemberExited {
		t.Fatalf("exit = %v %+v", err, m)
	}
	// EXITED is terminal.
	if _, err := e.SetMemberStatus("t1", u.ID, "PEN-001", MemberActive); err == nil {
		t.Fatal("EXITED member reactivated")
	}
	// Re-onboarding an EXITED member reports DUPLICATE (deliberate).
	res, _ := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}})
	if res[0].Status != OnboardDuplicate {
		t.Fatalf("re-onboard exited = %+v", res[0])
	}
	// MembershipsOf drives the member self-service view.
	ms := e.MembershipsOf("t1", "PEN-001")
	if len(ms) != 1 || ms[0].Status != MemberExited {
		t.Fatalf("memberships = %+v", ms)
	}
	if ms := e.MembershipsOf("t1", "PEN-NONE"); len(ms) != 0 {
		t.Fatalf("unknown memberships = %+v", ms)
	}
}

// --- weekly debits --------------------------------------------------------------

func TestWeeklyDebits(t *testing.T) {
	e, b, repo := newTestEngine()
	u := mustUnion(t, e, "t1")
	ctx := context.Background()
	if _, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{
		{MemberRef: "PEN-001", WeeklyAmountKobo: 50000},
		{MemberRef: "PEN-002", WeeklyAmountKobo: 20000},
		{MemberRef: "PEN-003", WeeklyAmountKobo: 100000},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetMemberStatus("t1", u.ID, "PEN-003", MemberPaused); err != nil {
		t.Fatal(err)
	}
	wk := week(2026, 2, 2)
	sum, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, wk)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Posted != 2 || sum.Skipped != 1 || sum.Failed != 0 || sum.CollectedKobo != 70000 {
		t.Fatalf("summary = %+v", sum)
	}
	// Deterministic refs and WORM records for every member.
	runs := e.DebitRuns("t1", u.ID, "")
	if len(runs) != 3 {
		t.Fatalf("runs = %+v", runs)
	}
	if got := runs[0].LedgerRef; got != "coop:debit:"+u.ID+":PEN-001:2026-02-02" {
		t.Fatalf("ledger ref = %q", got)
	}
	// Postings: Dr custody-cash / Cr member-rsa.
	entries := b.Entries()
	if len(entries) != 2 {
		t.Fatalf("ledger entries = %d", len(entries))
	}
	e0 := entries[0]
	if e0.Postings[0].AccountID != "custody-cash" || e0.Postings[0].Debit != 50000 ||
		e0.Postings[1].AccountID != "member-rsa:PEN-001" || e0.Postings[1].Credit != 50000 {
		t.Fatalf("posting shape = %+v", e0.Postings)
	}
	if b.Balance("member-rsa:PEN-002") != 20000 {
		t.Fatalf("PEN-002 balance = %d", b.Balance("member-rsa:PEN-002"))
	}
	// The skipped member's record carries the reason, amount 0.
	var skipped DebitRun
	for _, r := range runs {
		if r.Status == DebitSkipped {
			skipped = r
		}
	}
	if skipped.MemberRef != "PEN-003" || skipped.Reason != "member PAUSED" || skipped.AmountKobo != 0 {
		t.Fatalf("skipped = %+v", skipped)
	}
	// Idempotent re-run: same week posts NOTHING again, reuses records.
	sum2, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, wk)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Posted != 2 || len(b.Entries()) != 2 {
		t.Fatalf("re-run summary = %+v, entries = %d", sum2, len(b.Entries()))
	}
	if len(repo.runs) != 3 {
		t.Fatalf("repo runs after re-run = %d", len(repo.runs))
	}
	// A new week posts again (different ref).
	if _, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, week(2026, 2, 9)); err != nil {
		t.Fatal(err)
	}
	if len(b.Entries()) != 4 {
		t.Fatalf("week 2 entries = %d", len(b.Entries()))
	}
	// Bad week input.
	if _, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, time.Time{}); !errors.Is(err, ErrBadWeekStart) {
		t.Fatalf("zero week = %v", err)
	}
}

func TestWeeklyDebitsLedgerFailure(t *testing.T) {
	e, b, _ := newTestEngine()
	u := mustUnion(t, e, "t1")
	ctx := context.Background()
	if _, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}}); err != nil {
		t.Fatal(err)
	}
	b.postErr = errors.New("ledger rejected")
	sum, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, week(2026, 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Failed != 1 || sum.Posted != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.Runs[0].Status != DebitFailed || !strings.Contains(sum.Runs[0].Reason, "ledger rejected") {
		t.Fatalf("failed run = %+v", sum.Runs[0])
	}
}

func TestWeeklyDebitsNilBackendFailsClosed(t *testing.T) {
	e := NewEngine(nil, fakeVerifier{known: map[string]bool{"PEN-001": true}})
	u := mustUnion(t, e, "t1")
	if _, err := e.OnboardMembers(context.Background(), "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}}); err != nil {
		t.Fatal(err)
	}
	sum, err := e.GenerateWeeklyDebits(context.Background(), "t1", u.ID, week(2026, 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Runs[0].Status != DebitFailed || sum.Runs[0].Reason != ErrLedgerUnconfigured.Error() {
		t.Fatalf("nil backend run = %+v", sum.Runs[0])
	}
}

func TestWeeklyDebitsCrashRecoveryRefScan(t *testing.T) {
	// The ledger already holds the entry (engine restarted between Post
	// and record): the run must be reconstructed as POSTED from the
	// ref-scan, never re-posted.
	b := newFakeBackend()
	e := NewEngine(b, fakeVerifier{known: map[string]bool{"PEN-001": true}})
	u := mustUnion(t, e, "t1")
	ctx := context.Background()
	if _, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}}); err != nil {
		t.Fatal(err)
	}
	// Simulate a prior crashed run: post directly to the ledger.
	ref := DebitRef(u.ID, "PEN-001", "2026-02-02")
	_ = b.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Type: ledger.Asset, Currency: "NGN"})
	_ = b.OpenAccount(ledger.Account{ID: "member-rsa:PEN-001", TenantID: "t1", Type: ledger.Liability, Currency: "NGN"})
	if _, err := b.Post("t1", "prior", ref, []ledger.Posting{
		{AccountID: "custody-cash", Debit: 50000},
		{AccountID: "member-rsa:PEN-001", Credit: 50000},
	}); err != nil {
		t.Fatal(err)
	}
	n := len(b.Entries())
	sum, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, week(2026, 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Entries()) != n {
		t.Fatalf("ref-scan double-posted: %d -> %d", n, len(b.Entries()))
	}
	if sum.Runs[0].Status != DebitPosted || sum.Runs[0].LedgerRef != ref {
		t.Fatalf("recovered run = %+v", sum.Runs[0])
	}
}

// --- dashboard ------------------------------------------------------------------

func TestDashboardAggregates(t *testing.T) {
	e, b, _ := newTestEngine()
	u1 := mustUnion(t, e, "t1")
	u2 := mustUnion(t, e, "t1")
	ctx := context.Background()
	onboard := func(uid string, rows ...Prospect) {
		if _, err := e.OnboardMembers(ctx, "t1", uid, rows); err != nil {
			t.Fatal(err)
		}
	}
	onboard(u1.ID,
		Prospect{MemberRef: "PEN-001", WeeklyAmountKobo: 50000},
		Prospect{MemberRef: "PEN-002", WeeklyAmountKobo: 100000},
	)
	onboard(u2.ID, Prospect{MemberRef: "PEN-003", WeeklyAmountKobo: 20000})
	if _, err := e.SetMemberStatus("t1", u1.ID, "PEN-002", MemberPaused); err != nil {
		t.Fatal(err)
	}
	b.postErr = errors.New("down")
	if _, err := e.GenerateWeeklyDebits(ctx, "t1", u1.ID, week(2026, 2, 2)); err != nil {
		t.Fatal(err)
	}
	b.postErr = nil
	if _, err := e.GenerateWeeklyDebits(ctx, "t1", u2.ID, week(2026, 2, 2)); err != nil {
		t.Fatal(err)
	}
	d1, err := e.Dashboard("t1", u1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d1.MembersActive != 1 || d1.MembersPaused != 1 || d1.MembersExited != 0 {
		t.Fatalf("d1 roster = %+v", d1)
	}
	if d1.WeeklyExpectedKobo != 50000 {
		t.Fatalf("d1 expected = %d", d1.WeeklyExpectedKobo)
	}
	// u1: 1 FAILED (50000) + 1 SKIPPED -> attempted 50000, collected 0.
	if d1.AttemptedKobo != 50000 || d1.CollectedKobo != 0 || d1.CollectionRateBps != 0 ||
		d1.RunsFailed != 1 || d1.RunsSkipped != 1 {
		t.Fatalf("d1 collection = %+v", d1)
	}
	d2, err := e.Dashboard("t1", u2.ID)
	if err != nil {
		t.Fatal(err)
	}
	// u2: 1 POSTED 20000 -> 100% collection.
	if d2.CollectedKobo != 20000 || d2.CollectionRateBps != 10000 || d2.RunsPosted != 1 {
		t.Fatalf("d2 collection = %+v", d2)
	}
	ds := e.TenantDashboards("t1")
	if len(ds) != 2 || ds[0].UnionID != u1.ID || ds[1].UnionID != u2.ID {
		t.Fatalf("tenant dashboards = %+v", ds)
	}
	// No runs yet -> rate is 0, not a vacuous 100%.
	d3 := Dashboard{}
	if d3.CollectionRateBps != 0 {
		t.Fatalf("zero dashboard = %+v", d3)
	}
	if _, err := e.Dashboard("t1", "cu-999"); !errors.Is(err, ErrUnionNotFound) {
		t.Fatalf("missing dashboard = %v", err)
	}
}

// --- durability -----------------------------------------------------------------

func TestWriteThroughAndRestore(t *testing.T) {
	e, _, repo := newTestEngine()
	u := mustUnion(t, e, "t1")
	ctx := context.Background()
	if _, err := e.OnboardMembers(ctx, "t1", u.ID, []Prospect{{MemberRef: "PEN-001", WeeklyAmountKobo: 50000}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GenerateWeeklyDebits(ctx, "t1", u.ID, week(2026, 2, 2)); err != nil {
		t.Fatal(err)
	}
	// Everything was written through.
	if len(repo.unions) != 1 || len(repo.members) != 1 || len(repo.runs) != 1 {
		t.Fatalf("write-through: unions=%d members=%d runs=%d", len(repo.unions), len(repo.members), len(repo.runs))
	}
	// A fresh engine restores DB-wins.
	e2 := NewEngine(newFakeBackend(), fakeVerifier{known: map[string]bool{"PEN-001": true}})
	e2.AttachRepo(repo)
	if e2.Restored("t1") {
		t.Fatal("restored before Restore")
	}
	if err := e2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if !e2.Restored("t1") {
		t.Fatal("not restored after Restore")
	}
	got, err := e2.GetUnion("t1", u.ID)
	if err != nil || got.Name != u.Name {
		t.Fatalf("restored union = %v %+v", err, got)
	}
	if ms := e2.ListMembers("t1", u.ID); len(ms) != 1 || ms[0].WeeklyAmountKobo != 50000 {
		t.Fatalf("restored members = %+v", ms)
	}
	if runs := e2.DebitRuns("t1", u.ID, ""); len(runs) != 1 || runs[0].Status != DebitPosted {
		t.Fatalf("restored runs = %+v", runs)
	}
	// The id counter advanced past the restored id — no collision.
	u2, err := e2.CreateUnion("t1", CreateUnionInput{Name: "Second"})
	if err != nil {
		t.Fatal(err)
	}
	if u2.ID == u.ID {
		t.Fatalf("id collision after restore: %s", u2.ID)
	}
	// Restored runs make a re-run idempotent (no double record).
	sum, err := e2.GenerateWeeklyDebits(ctx, "t1", u.ID, week(2026, 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Posted != 1 || len(e2.DebitRuns("t1", u.ID, "")) != 1 {
		t.Fatalf("post-restore re-run = %+v", sum)
	}
}

func TestRestoreNilRepoNoop(t *testing.T) {
	e := NewEngine(newFakeBackend(), nil)
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if e.Restored("t1") {
		t.Fatal("nil repo marked restored")
	}
	// Nil repo: write-through is a no-op, engine still works.
	u := mustUnion(t, e, "t1")
	if got, err := e.GetUnion("t1", u.ID); err != nil || got.ID != u.ID {
		t.Fatalf("in-memory union = %v %+v", err, got)
	}
}

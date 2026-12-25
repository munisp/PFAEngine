package pcc

// Wave 12 Track A unit tests: PCC evidence-pack lifecycle, dual control,
// fail-closed evidence recompute with stub seams, cert issuance +
// one-year expiry, DB-wins restore, audit + event emission.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
)

// --- stub seams ------------------------------------------------------------

type stubArrears struct {
	positions []ArrearsPosition
	err       error
	seen      bool
}

func (s *stubArrears) OutstandingArrears(_ context.Context, _, _ string, _ time.Time) ([]ArrearsPosition, error) {
	s.seen = true
	return s.positions, s.err
}

type stubGroupLife struct {
	valid  bool
	detail string
	err    error
	seen   bool
}

func (s *stubGroupLife) GroupLifeValid(_ context.Context, _, _ string, _ time.Time) (bool, string, error) {
	s.seen = true
	return s.valid, s.detail, s.err
}

type fakeBus struct {
	mu     sync.Mutex
	topics []string
}

func (b *fakeBus) Publish(e events.Envelope) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.topics = append(b.topics, e.Topic)
}

func (b *fakeBus) has(topic string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range b.topics {
		if t == topic {
			return true
		}
	}
	return false
}

type fakeRepo struct {
	mu   sync.Mutex
	rows map[string]Application
}

func newFakeRepo() *fakeRepo { return &fakeRepo{rows: map[string]Application{}} }

func (r *fakeRepo) Save(_ context.Context, app Application) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[app.TenantID+"/"+app.ID] = app
	return nil
}

func (r *fakeRepo) Get(_ context.Context, tenantID, id string) (Application, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.rows[tenantID+"/"+id]
	return a, ok, nil
}

func (r *fakeRepo) LoadAll(_ context.Context, tenantID string) ([]Application, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Application
	for k, a := range r.rows {
		if strings.HasPrefix(k, tenantID+"/") {
			out = append(out, a)
		}
	}
	return out, nil
}

func allowAll(_ context.Context, _, _ string) bool { return true }

func newTestEngine() *Engine {
	e := NewEngine(nil, nil)
	e.SetEmployerLookup(EmployerLookupFunc(allowAll))
	return e
}

// --- creation --------------------------------------------------------------

func TestNewApplicationLifecycle(t *testing.T) {
	e := newTestEngine()
	ctx := context.Background()

	app, err := e.NewApplication(ctx, "t1", "emp-1", 2025, "maker")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != StatusDraft || app.ID == "" || app.PeriodYear != 2025 {
		t.Fatalf("unexpected app %+v", app)
	}

	// One active application per employer/year.
	if _, err := e.NewApplication(ctx, "t1", "emp-1", 2025, "maker"); !errors.Is(err, ErrActiveExists) {
		t.Fatalf("dup active = %v", err)
	}
	// Another year or another employer is fine.
	if _, err := e.NewApplication(ctx, "t1", "emp-1", 2026, "maker"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.NewApplication(ctx, "t1", "emp-2", 2025, "maker"); err != nil {
		t.Fatal(err)
	}
	// Invalid years rejected (PRA regime starts 2004).
	if _, err := e.NewApplication(ctx, "t1", "emp-1", 1999, "maker"); !errors.Is(err, ErrInvalidYear) {
		t.Fatalf("bad year = %v", err)
	}
	if _, err := e.NewApplication(ctx, "t1", "emp-1", time.Now().Year()+5, "maker"); !errors.Is(err, ErrInvalidYear) {
		t.Fatalf("far-future year = %v", err)
	}
}

func TestNewApplicationEmployerLookup(t *testing.T) {
	e := NewEngine(nil, nil)
	e.SetEmployerLookup(EmployerLookupFunc(func(_ context.Context, _, id string) bool {
		return id == "emp-1"
	}))
	if _, err := e.NewApplication(context.Background(), "t1", "emp-9", 2025, "m"); !errors.Is(err, ErrEmployerNotFound) {
		t.Fatalf("unknown employer = %v", err)
	}
	if _, err := e.NewApplication(context.Background(), "t1", "emp-1", 2025, "m"); err != nil {
		t.Fatal(err)
	}
}

// --- evidence --------------------------------------------------------------

func TestRefreshEvidenceFailClosed(t *testing.T) {
	e := newTestEngine() // no ArrearsSource, no GroupLifeChecker wired
	ctx := context.Background()
	app, _ := e.NewApplication(ctx, "t1", "emp-1", 2025, "m")

	app, err := e.RefreshEvidence(ctx, "t1", app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != StatusEvidenceReady {
		t.Fatalf("status %s", app.Status)
	}
	if app.ContributionsClear || app.GroupLifeValid {
		t.Fatalf("fail-closed violated: %+v", app)
	}
	if app.Evidence == nil {
		t.Fatal("no evidence pack")
	}
	joined := strings.Join(app.Evidence.Findings, "; ")
	if !strings.Contains(joined, "remittance record unverified (arrears source not wired)") ||
		!strings.Contains(joined, "group life cover unverified (checker not wired)") {
		t.Fatalf("findings %q", joined)
	}
	if app.Evidence.Remittance.Source != "unwired" || app.Evidence.GroupLife.Source != "unwired" {
		t.Fatalf("sources %+v", app.Evidence)
	}
}

func TestRefreshEvidenceWithStubs(t *testing.T) {
	e := newTestEngine()
	arrears := &stubArrears{positions: []ArrearsPosition{
		{Reference: "penalty:emp-1:2025-01:1", Period: "2025-01", Outstanding: money.NGN(200)},
		{Reference: "penalty:emp-1:2025-02:1", Period: "2025-02", Outstanding: money.NGN(300)},
	}}
	gl := &stubGroupLife{valid: true, detail: "policy GL-99 valid to 2026-06"}
	e.SetArrearsSource(arrears)
	e.SetGroupLifeChecker(gl)
	ctx := context.Background()
	app, _ := e.NewApplication(ctx, "t1", "emp-1", 2025, "m")

	app, err := e.RefreshEvidence(ctx, "t1", app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !arrears.seen || !gl.seen {
		t.Fatal("seams not consulted")
	}
	if app.ContributionsClear {
		t.Fatal("outstanding arrears must block contributions_clear")
	}
	if app.PenaltiesOutstanding != money.NGN(500) {
		t.Fatalf("penalties %d", app.PenaltiesOutstanding)
	}
	if app.Evidence.Remittance.OutstandingPenaltyCharges != 2 || app.Evidence.Remittance.PeriodsWithArrears != 2 {
		t.Fatalf("remittance %+v", app.Evidence.Remittance)
	}
	if !app.GroupLifeValid || app.Evidence.GroupLife.Detail != "policy GL-99 valid to 2026-06" {
		t.Fatalf("group life %+v", app.Evidence.GroupLife)
	}

	// Clean record: arrears cleared -> contributions_clear.
	arrears.positions = nil
	app, err = e.RefreshEvidence(ctx, "t1", app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !app.ContributionsClear || app.PenaltiesOutstanding != 0 {
		t.Fatalf("clean record expected: %+v", app)
	}

	// Checker error fails closed too.
	gl.valid, gl.err = false, errors.New("registry down")
	app, err = e.RefreshEvidence(ctx, "t1", app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if app.GroupLifeValid || !strings.Contains(strings.Join(app.Evidence.Findings, ";"), "checker failed") {
		t.Fatalf("checker failure must fail closed: %+v", app.Evidence)
	}
}

// --- submit / review (dual control) ----------------------------------------

func issueReady(t *testing.T, e *Engine, tenant, emp string, year int) Application {
	t.Helper()
	e.SetArrearsSource(&stubArrears{})
	e.SetGroupLifeChecker(&stubGroupLife{valid: true, detail: "ok"})
	ctx := context.Background()
	app, err := e.NewApplication(ctx, tenant, emp, year, "maker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RefreshEvidence(ctx, tenant, app.ID); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestSubmitRequiresEvidence(t *testing.T) {
	e := newTestEngine()
	ctx := context.Background()
	app, _ := e.NewApplication(ctx, "t1", "emp-1", 2025, "m")
	if _, err := e.Submit("t1", app.ID, "maker"); !errors.Is(err, ErrEvidenceRequired) {
		t.Fatalf("submit w/o evidence = %v", err)
	}
	if _, err := e.Submit("t1", app.ID, ""); !errors.Is(err, ErrActorRequired) {
		t.Fatalf("empty actor = %v", err)
	}
}

func TestApproveLifecycleDualControl(t *testing.T) {
	e := newTestEngine()
	aud := audit.NewStore()
	e.audit = aud
	bus := &fakeBus{}
	e.SetBus(bus)
	app := issueReady(t, e, "t1", "emp-1", 2025)

	sub, err := e.Submit("t1", app.ID, "maker-ada")
	if err != nil {
		t.Fatal(err)
	}
	if sub.Status != StatusSubmitted || sub.SubmittedBy != "maker-ada" || sub.SubmittedAt == nil {
		t.Fatalf("submitted %+v", sub)
	}

	// Evidence is frozen once submitted.
	if _, err := e.RefreshEvidence(context.Background(), "t1", app.ID); !errors.Is(err, ErrEvidenceImmutable) {
		t.Fatalf("refresh after submit = %v", err)
	}
	// Dual control: reviewer must differ from the submitter.
	if _, err := e.Review("t1", app.ID, "maker-ada", true, "", ""); !errors.Is(err, ErrMakerChecker) {
		t.Fatalf("same-approver = %v", err)
	}
	if _, err := e.Review("t1", app.ID, "", true, "", ""); !errors.Is(err, ErrReviewerRequired) {
		t.Fatalf("empty reviewer = %v", err)
	}
	// A different checker approves.
	out, err := e.Review("t1", app.ID, "checker-bola", true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != StatusIssued {
		t.Fatalf("status %s", out.Status)
	}
	wantRef := "PCC-t1-2025-1"
	if out.CertRef != wantRef {
		t.Fatalf("cert_ref %q want %q", out.CertRef, wantRef)
	}
	if out.IssuedAt == nil || out.ExpiresAt == nil {
		t.Fatal("issued/expires not set")
	}
	if got := out.IssuedAt.AddDate(1, 0, 0); !got.Equal(*out.ExpiresAt) {
		t.Fatalf("expires %v != issued+1y %v", out.ExpiresAt, got)
	}
	if out.ReviewedBy != "checker-bola" {
		t.Fatalf("reviewer %q", out.ReviewedBy)
	}
	// ISSUED is immutable: no further review.
	if _, err := e.Review("t1", app.ID, "checker-chidi", false, "late", ""); !errors.Is(err, ErrNotReviewable) {
		t.Fatalf("re-review = %v", err)
	}
	if !bus.has(TopicSubmitted) || !bus.has(TopicIssued) {
		t.Fatalf("topics %v", bus.topics)
	}
	// Audit chain carries both transitions.
	var submittedAct, issuedAct bool
	for _, ev := range aud.Events() {
		if ev.Action == "pcc.submitted" && ev.Actor == "maker-ada" {
			submittedAct = true
		}
		if ev.Action == "pcc.issued" && ev.Actor == "checker-bola" {
			issuedAct = true
		}
	}
	if !submittedAct || !issuedAct {
		t.Fatal("audit records missing")
	}
}

func TestExplicitCertRefAndSequence(t *testing.T) {
	e := newTestEngine()
	a1 := issueReady(t, e, "t1", "emp-1", 2025)
	_, _ = e.Submit("t1", a1.ID, "m")
	out, err := e.Review("t1", a1.ID, "c", true, "", "PCC-CUSTOM-1")
	if err != nil || out.CertRef != "PCC-CUSTOM-1" {
		t.Fatalf("explicit cert ref = %v %+v", err, out)
	}
	a2 := issueReady(t, e, "t1", "emp-2", 2025)
	_, _ = e.Submit("t1", a2.ID, "m")
	out2, err := e.Review("t1", a2.ID, "c", true, "", "")
	if err != nil || out2.CertRef != "PCC-t1-2025-2" {
		t.Fatalf("generated seq = %v %+v", err, out2)
	}
}

func TestRejectLifecycle(t *testing.T) {
	e := newTestEngine()
	app := issueReady(t, e, "t1", "emp-1", 2025)
	_, _ = e.Submit("t1", app.ID, "maker")

	if _, err := e.Review("t1", app.ID, "checker", false, "", ""); !errors.Is(err, ErrReasonRequired) {
		t.Fatalf("reasonless reject = %v", err)
	}
	out, err := e.Review("t1", app.ID, "checker", false, "group life lapsed", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != StatusRejected || out.Notes != "group life lapsed" {
		t.Fatalf("rejected %+v", out)
	}
	// REJECTED frees the employer/year slot.
	if _, err := e.NewApplication(context.Background(), "t1", "emp-1", 2025, "maker"); err != nil {
		t.Fatalf("slot not freed: %v", err)
	}
}

// --- expiry ----------------------------------------------------------------

func TestExpire(t *testing.T) {
	e := newTestEngine()
	aud := audit.NewStore()
	e.audit = aud
	app := issueReady(t, e, "t1", "emp-1", 2025)
	_, _ = e.Submit("t1", app.ID, "maker")
	issued, err := e.Review("t1", app.ID, "checker", true, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Non-issued rows cannot expire.
	draft, _ := e.NewApplication(context.Background(), "t1", "emp-2", 2025, "m")
	if _, _, err := e.Expire("t1", draft.ID, time.Now().UTC()); !errors.Is(err, ErrNotExpirable) {
		t.Fatalf("expire draft = %v", err)
	}
	// Still valid: no-op.
	if _, expired, err := e.Expire("t1", issued.ID, issued.ExpiresAt.Add(-time.Hour)); err != nil || expired {
		t.Fatalf("early expire = %v, %v", expired, err)
	}
	// Past the one-year validity: ISSUED -> EXPIRED.
	out, expired, err := e.Expire("t1", issued.ID, issued.ExpiresAt.Add(time.Second))
	if err != nil || !expired || out.Status != StatusExpired {
		t.Fatalf("expire = %v %v %+v", expired, err, out)
	}
	// EXPIRED frees the slot.
	if _, err := e.NewApplication(context.Background(), "t1", "emp-1", 2025, "m"); err != nil {
		t.Fatalf("slot not freed after expiry: %v", err)
	}
	var expiredAct bool
	for _, ev := range aud.Events() {
		if ev.Action == "pcc.expired" {
			expiredAct = true
		}
	}
	if !expiredAct {
		t.Fatal("pcc.expired audit missing")
	}
}

// --- restore / persistence --------------------------------------------------

func TestRestoreDBWins(t *testing.T) {
	repo := newFakeRepo()
	e := newTestEngine()
	e.AttachRepo(repo)
	ctx := context.Background()

	// Build a submitted application (write-through populates the repo).
	app := issueReady(t, e, "t1", "emp-1", 2025)
	if _, err := e.Submit("t1", app.ID, "maker"); err != nil {
		t.Fatal(err)
	}

	// A fresh engine restores the tenant's rows (DB-wins per id) and
	// continues the id sequence past what the DB knows.
	e2 := newTestEngine()
	e2.AttachRepo(repo)
	if err := e2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	got, ok := e2.Get("t1", app.ID)
	if !ok || got.Status != StatusSubmitted || got.SubmittedBy != "maker" {
		t.Fatalf("restored %+v ok=%v", got, ok)
	}
	next, err := e2.NewApplication(ctx, "t1", "emp-9", 2025, "m")
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == app.ID {
		t.Fatalf("id sequence not advanced: %q", next.ID)
	}
	// Idempotent restore.
	if err := e2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e2.Get("t1", next.ID); got.ID != next.ID {
		t.Fatal("second restore clobbered in-memory state")
	}
}

func TestNilSafety(t *testing.T) {
	e := NewEngine(nil, nil) // no audit, no repo, no seams
	e.SetBus(nil)            // must not panic
	ctx := context.Background()
	// Restore without a repo is a no-op.
	if err := e.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	app, err := e.NewApplication(ctx, "t1", "emp-1", 2025, "m")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RefreshEvidence(ctx, "t1", app.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit("t1", app.ID, "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Review("t1", app.ID, "c", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if apps := e.List("t1", ""); len(apps) != 1 {
		t.Fatalf("list %d", len(apps))
	}
	if _, ok := e.Get("t1", "nope"); ok {
		t.Fatal("get unknown")
	}
}

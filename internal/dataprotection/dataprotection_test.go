package dataprotection

// Wave 13 (Track C) engine tests: DPO appointment (one ACTIVE per
// tenant), DPIA register + approval gate, processor agreements, the
// annual NDPC audit return (due 31 March; breach when unsubmitted past
// due), the NDPA s.40 breach workflow, VAPT engagements with the
// 12-month annual-cadence flag, the consolidated pack, write-through
// persistence (never fatal) and DB-wins Restore.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

var testNow = time.Date(2027, 3, 1, 7, 3, 0, 0, time.UTC)

// fakeRepo is the in-memory Repo double recording every write-through.
type fakeRepo struct {
	mu         sync.Mutex
	dpos       map[string]DPO
	dpias      map[string]DPIA
	processors map[string]ProcessorAgreement
	returns    map[string]AuditReturn
	breaches   map[string]Breach
	vapt       map[string]VAPTEngagement
	fail       error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		dpos: map[string]DPO{}, dpias: map[string]DPIA{},
		processors: map[string]ProcessorAgreement{}, returns: map[string]AuditReturn{},
		breaches: map[string]Breach{}, vapt: map[string]VAPTEngagement{},
	}
}

func (f *fakeRepo) err() error { return f.fail }

func (f *fakeRepo) SaveDPO(_ context.Context, d DPO) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.dpos[d.TenantID+"|"+d.ID] = d
	return nil
}

func (f *fakeRepo) SaveDPIA(_ context.Context, d DPIA) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.dpias[d.TenantID+"|"+d.ID] = d
	return nil
}

func (f *fakeRepo) SaveProcessor(_ context.Context, p ProcessorAgreement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.processors[p.TenantID+"|"+p.ID] = p
	return nil
}

func (f *fakeRepo) SaveAuditReturn(_ context.Context, a AuditReturn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.returns[a.TenantID+"|"+a.ID] = a
	return nil
}

func (f *fakeRepo) SaveBreach(_ context.Context, b Breach) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.breaches[b.TenantID+"|"+b.ID] = b
	return nil
}

func (f *fakeRepo) SaveVAPT(_ context.Context, v VAPTEngagement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.vapt[v.TenantID+"|"+v.ID] = v
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, tenantID string) (LoadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var res LoadResult
	for k, d := range f.dpos {
		if strings.HasPrefix(k, tenantID+"|") {
			res.DPOs = append(res.DPOs, d)
		}
	}
	for k, d := range f.dpias {
		if strings.HasPrefix(k, tenantID+"|") {
			res.DPIAs = append(res.DPIAs, d)
		}
	}
	for k, p := range f.processors {
		if strings.HasPrefix(k, tenantID+"|") {
			res.Processors = append(res.Processors, p)
		}
	}
	for k, a := range f.returns {
		if strings.HasPrefix(k, tenantID+"|") {
			res.AuditReturns = append(res.AuditReturns, a)
		}
	}
	for k, b := range f.breaches {
		if strings.HasPrefix(k, tenantID+"|") {
			res.Breaches = append(res.Breaches, b)
		}
	}
	for k, v := range f.vapt {
		if strings.HasPrefix(k, tenantID+"|") {
			res.VAPT = append(res.VAPT, v)
		}
	}
	return res, nil
}

// auditRecorder captures the engine audit-hook events.
type auditRecorder struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (a *auditRecorder) hook() AuditHook {
	return func(ev AuditEvent) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.events = append(a.events, ev)
	}
}

func (a *auditRecorder) actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.events))
	for i, ev := range a.events {
		out[i] = ev.Action
	}
	return out
}

func TestDPOAppointmentOneActive(t *testing.T) {
	e := NewEngine()
	rec := &auditRecorder{}
	e.SetAuditHook(rec.hook())

	first, err := e.AppointDPO("t1", "ops-ada", DPOInput{Name: "Ada Obi", Email: "ada@pfa.ng"})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Active {
		t.Fatal("first DPO must be ACTIVE")
	}
	second, err := e.AppointDPO("t1", "ops-ada", DPOInput{Name: "Bala Yusuf", Email: "bala@pfa.ng"})
	if err != nil {
		t.Fatal(err)
	}
	active, ok := e.ActiveDPO("t1")
	if !ok || active.ID != second.ID {
		t.Fatalf("active DPO = %+v, want the second appointment", active)
	}
	history := e.DPOs("t1")
	if len(history) != 2 {
		t.Fatalf("history = %d, want 2", len(history))
	}
	retired := 0
	for _, d := range history {
		if d.Active {
			retired++
		}
	}
	if retired != 1 {
		t.Fatalf("exactly one ACTIVE DPO expected, got %d", retired)
	}
	// Audit hook: appointment + retirement + appointment.
	want := []string{"dataprotection.dpo_appointed", "dataprotection.dpo_retired", "dataprotection.dpo_appointed"}
	got := rec.actions()
	if len(got) != len(want) {
		t.Fatalf("audit actions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("audit actions = %v, want %v", got, want)
		}
	}
	// Tenant isolation.
	if _, ok := e.ActiveDPO("t2"); ok {
		t.Fatal("tenant t2 must have no DPO")
	}
}

func TestDPOValidation(t *testing.T) {
	e := NewEngine()
	if _, err := e.AppointDPO("t1", "", DPOInput{Name: "A", Email: "a@b.ng"}); !errors.Is(err, ErrActorRequired) {
		t.Fatalf("err = %v, want ErrActorRequired", err)
	}
	if _, err := e.AppointDPO("t1", "ops", DPOInput{Name: "", Email: "a@b.ng"}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	if _, err := e.AppointDPO("", "ops", DPOInput{Name: "A", Email: "a@b.ng"}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
}

func TestDPIAWorkflow(t *testing.T) {
	e := NewEngine()
	review := time.Date(2028, 1, 31, 0, 0, 0, 0, time.UTC)
	d, err := e.RegisterDPIA("t1", "ops", DPIAInput{
		Title: "RSA biodata processing", Purpose: "pension administration",
		Risk: RiskMedium, ReviewDue: review,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != DPIADraft {
		t.Fatalf("status = %s, want DRAFT", d.Status)
	}
	appr, err := e.ApproveDPIA("t1", "dpo-ada", d.ID, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if appr.Status != DPIAApproved || appr.ApprovedBy != "dpo-ada" || appr.ApprovedAt == nil {
		t.Fatalf("approved DPIA = %+v", appr)
	}
	if _, err := e.ApproveDPIA("t1", "dpo-ada", d.ID, testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("double approve err = %v, want ErrBadTransition", err)
	}
	// HIGH risk cannot be approved without mitigations.
	high, err := e.RegisterDPIA("t1", "ops", DPIAInput{
		Title: "Biometric matching", Purpose: "liveness", Risk: RiskHigh, ReviewDue: review,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApproveDPIA("t1", "dpo-ada", high.ID, testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("HIGH/no-mitigations approve err = %v, want ErrBadTransition", err)
	}
	high2, err := e.RegisterDPIA("t1", "ops", DPIAInput{
		Title: "Cloud hosting", Purpose: "infrastructure", Risk: RiskHigh,
		Mitigations: "encryption at rest + residency", ReviewDue: review,
	})
	if err != nil {
		t.Fatal(err)
	}
	approved, err := e.ApproveDPIA("t1", "dpo-ada", high2.ID, testNow)
	if err != nil {
		t.Fatalf("HIGH with mitigations must approve: %v", err)
	}
	// Bad risk rejected.
	if _, err := e.RegisterDPIA("t1", "ops", DPIAInput{
		Title: "x", Purpose: "y", Risk: "SEVERE", ReviewDue: review,
	}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	// Review-overdue flag.
	if approved.ReviewOverdue(testNow) {
		t.Fatal("review due 2028 is not overdue at 2027-03")
	}
	if !approved.ReviewOverdue(time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("review due 2028-01-31 must be overdue at 2028-02-01")
	}
}

func TestProcessorRegister(t *testing.T) {
	e := NewEngine()
	p, err := e.RegisterProcessor("t1", "ops", ProcessorInput{
		Vendor: "Termii", Purpose: "SMS dispatch",
		SignedOn:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresOn: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Expired(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("agreement must not be expired mid-term")
	}
	if !p.Expired(time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("agreement must be expired past expires_on")
	}
	if _, err := e.RegisterProcessor("t1", "ops", ProcessorInput{
		Vendor: "X", Purpose: "y",
		SignedOn: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), ExpiresOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	if len(e.Processors("t1")) != 1 {
		t.Fatal("register must hold exactly one agreement")
	}
}

func TestAuditReturnLifecycle(t *testing.T) {
	e := NewEngine()
	// Due 31 March of the following year.
	if got := AuditReturnDueDate(2026); got.Format("2006-01-02") != "2027-03-31" {
		t.Fatalf("due date = %s, want 2027-03-31", got)
	}
	a, err := e.EnsureAuditReturn("t1", "ops", 2026)
	if err != nil {
		t.Fatal(err)
	}
	if a.Submitted || a.Ref != "" {
		t.Fatalf("fresh return = %+v", a)
	}
	// Idempotent open.
	again, err := e.EnsureAuditReturn("t1", "ops", 2026)
	if err != nil || again.ID != a.ID {
		t.Fatalf("EnsureAuditReturn not idempotent: %+v %v", again, err)
	}
	// Flags: due soon at 2027-03-01 (30 days out), overdue after 31 March.
	if a.Overdue(testNow) {
		t.Fatal("not overdue before the deadline")
	}
	if !a.DueWithin(testNow, 30*24*time.Hour) {
		t.Fatal("due within 30 days at 2027-03-01")
	}
	if !a.Overdue(time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("overdue past 31 March when unsubmitted")
	}
	// AuditReturnsDue lists the unsubmitted return inside the window.
	due := e.AuditReturnsDue("t1", testNow, 30*24*time.Hour)
	if len(due) != 1 || due[0].Year != 2026 {
		t.Fatalf("due = %+v", due)
	}
	// Submission requires the NDPC reference (fail-closed).
	if _, err := e.SubmitAuditReturn("t1", "ops", 2026, "", testNow); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	sub, err := e.SubmitAuditReturn("t1", "ops", 2026, "NDPC-AR-2027-0042", testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !sub.Submitted || sub.SubmittedAt == nil || sub.Ref != "NDPC-AR-2027-0042" {
		t.Fatalf("submitted return = %+v", sub)
	}
	// Idempotent on same ref; conflict on a different ref.
	if _, err := e.SubmitAuditReturn("t1", "ops", 2026, "NDPC-AR-2027-0042", testNow); err != nil {
		t.Fatalf("same-ref resubmit must be a no-op: %v", err)
	}
	if _, err := e.SubmitAuditReturn("t1", "ops", 2026, "OTHER", testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("err = %v, want ErrBadTransition", err)
	}
	// Submit opens the row when missing (auto-ensure).
	if _, err := e.SubmitAuditReturn("t1", "ops", 2027, "NDPC-AR-2028-0001", testNow); err != nil {
		t.Fatalf("submit auto-open: %v", err)
	}
	// Both returns submitted: nothing left due.
	if due := e.AuditReturnsDue("t1", testNow, 30*24*time.Hour); len(due) != 0 {
		t.Fatalf("due after submission = %+v", due)
	}
}

func TestBreachWorkflow(t *testing.T) {
	e := NewEngine()
	b, err := e.OpenBreach("t1", "ops", BreachInput{
		DetectedAt: testNow, Description: "member CSV emailed to wrong vendor",
		AffectedCount: 412, Severity: SeverityHigh,
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != BreachOpen {
		t.Fatalf("status = %s, want OPEN", b.Status)
	}
	if got := b.NDPCNotifyDeadline(); !got.Equal(testNow.Add(72 * time.Hour)) {
		t.Fatalf("72h deadline = %s", got)
	}
	// Closure blocked before NDPC notification.
	if _, err := e.CloseBreach("t1", "ops", b.ID, testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("err = %v, want ErrBadTransition", err)
	}
	// NDPC notification moves OPEN→CONTAINED.
	b, err = e.NotifyNDPC("t1", "ops", b.ID, testNow.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != BreachContained || b.NDPCNotifiedAt == nil {
		t.Fatalf("after NDPC notify = %+v", b)
	}
	if b.NDPCNotifyLate(testNow) {
		t.Fatal("notified within 72h — not late")
	}
	// HIGH severity also needs the subject notification before closure.
	if _, err := e.CloseBreach("t1", "ops", b.ID, testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("err = %v, want ErrBadTransition", err)
	}
	b, err = e.NotifySubjects("t1", "ops", b.ID, testNow.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	b, err = e.CloseBreach("t1", "ops", b.ID, testNow.Add(72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != BreachClosed {
		t.Fatalf("status = %s, want CLOSED", b.Status)
	}
	// Closed is terminal.
	if _, err := e.NotifyNDPC("t1", "ops", b.ID, testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("err = %v, want ErrBadTransition", err)
	}
	// Idempotent close.
	if _, err := e.CloseBreach("t1", "ops", b.ID, testNow); err != nil {
		t.Fatalf("re-close must be a no-op: %v", err)
	}
	// LOW severity closes with NDPC notification alone.
	low, err := e.OpenBreach("t1", "ops", BreachInput{Description: "misfiled letter", Severity: SeverityLow})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.NotifyNDPC("t1", "ops", low.ID, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseBreach("t1", "ops", low.ID, testNow); err != nil {
		t.Fatalf("LOW close after NDPC notify: %v", err)
	}
	// Validation: severity + description mandatory.
	if _, err := e.OpenBreach("t1", "ops", BreachInput{Description: "x", Severity: "FATAL"}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	if _, err := e.OpenBreach("t1", "ops", BreachInput{Severity: SeverityLow}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	// Late NDPC notice flagged (>72h outstanding).
	late, _ := e.OpenBreach("t1", "ops", BreachInput{DetectedAt: testNow, Description: "late case", Severity: SeverityMedium})
	if !late.NDPCNotifyLate(testNow.Add(73 * time.Hour)) {
		t.Fatal("72h+ outstanding NDPC notice must flag late")
	}
}

func TestVAPTAnnualCadence(t *testing.T) {
	e := NewEngine()
	// Never completed -> overdue with never=true.
	if _, overdue, never := e.VAPTOverdue("t1", testNow); !overdue || !never {
		t.Fatalf("never-completed flags = %v %v", overdue, never)
	}
	started := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	completed := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	v, err := e.RegisterVAPT("t1", "ops", VAPTInput{
		Vendor: "CyberSec Ltd", Scope: "internet-facing estate",
		StartedOn: started, CompletedOn: &completed,
		FindingsCritical: 1, FindingsHigh: 2, ReportRef: "VAPT-2026-001",
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.FindingsTotal() != 3 {
		t.Fatalf("findings total = %d, want 3", v.FindingsTotal())
	}
	// Completed 2026-02-20 + 12 months = 2027-02-20 -> not overdue at
	// 2027-02-20, overdue the day after.
	if _, overdue, never := e.VAPTOverdue("t1", time.Date(2027, 2, 20, 0, 0, 0, 0, time.UTC)); overdue || never {
		t.Fatalf("within cadence flags = %v %v", overdue, never)
	}
	last, overdue, never := e.VAPTOverdue("t1", testNow)
	if !overdue || never || last.ID != v.ID {
		t.Fatalf("overdue flags = %+v %v %v", last, overdue, never)
	}
	// PenCom reporting requires a completed engagement.
	open, err := e.RegisterVAPT("t1", "ops", VAPTInput{
		Vendor: "CyberSec Ltd", Scope: "2027 retest", StartedOn: time.Date(2027, 2, 25, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReportPencom("t1", "ops", open.ID, testNow); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("err = %v, want ErrBadTransition", err)
	}
	rep, err := e.ReportPencom("t1", "ops", v.ID, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PencomReportedAt == nil {
		t.Fatalf("pencom_reported = %+v", rep)
	}
	// Idempotent report.
	if _, err := e.ReportPencom("t1", "ops", v.ID, testNow); err != nil {
		t.Fatalf("re-report must be a no-op: %v", err)
	}
	// The open (uncompleted) engagement never feeds the cadence.
	if last, _, _ := e.VAPTOverdue("t1", testNow); last.ID != v.ID {
		t.Fatalf("last completed = %s, want %s", last.ID, v.ID)
	}
	// Validation.
	if _, err := e.RegisterVAPT("t1", "ops", VAPTInput{Vendor: "", Scope: "x", StartedOn: started}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
	before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := e.RegisterVAPT("t1", "ops", VAPTInput{
		Vendor: "v", Scope: "s", StartedOn: started, CompletedOn: &before,
	}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
}

func TestCompliancePack(t *testing.T) {
	e := NewEngine()
	if _, err := e.AppointDPO("t1", "ops", DPOInput{Name: "Ada", Email: "ada@pfa.ng"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RegisterDPIA("t1", "ops", DPIAInput{
		Title: "A", Purpose: "B", Risk: RiskLow, ReviewDue: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	open, _ := e.OpenBreach("t1", "ops", BreachInput{
		DetectedAt: testNow.Add(-100 * time.Hour), Description: "stale breach", Severity: SeverityMedium,
	})
	_ = open
	if _, err := e.RegisterProcessor("t1", "ops", ProcessorInput{
		Vendor: "V", Purpose: "P",
		SignedOn: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), ExpiresOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	pack := e.Pack("t1", testNow)
	if pack.DPO == nil || pack.DPO.Name != "Ada" {
		t.Fatalf("pack DPO = %+v", pack.DPO)
	}
	if pack.DPIACount != 1 || pack.DPIAApproved != 0 {
		t.Fatalf("pack DPIA counts = %d/%d", pack.DPIACount, pack.DPIAApproved)
	}
	if pack.OpenBreaches != 1 || len(pack.Breaches) != 1 {
		t.Fatalf("pack breaches = %d %+v", pack.OpenBreaches, pack.Breaches)
	}
	if pack.NDPCNoticesLate != 1 {
		t.Fatalf("late NDPC notices = %d, want 1 (detected 100h ago, unnotified)", pack.NDPCNoticesLate)
	}
	if pack.ProcessorsTotal != 1 || pack.ProcessorsExpired != 1 {
		t.Fatalf("pack processors = %d/%d", pack.ProcessorsTotal, pack.ProcessorsExpired)
	}
	// Filing year is 2026 at 2027-03-01: due 2027-03-31, due within 30
	// days even without a registered row.
	st := pack.AuditReturn
	if st.Year != 2026 || st.Submitted || st.Overdue || !st.DueSoon || st.Opened {
		t.Fatalf("pack audit-return status = %+v", st)
	}
	if !pack.VAPT.AnnualOverdue || !pack.VAPT.NeverCompleted {
		t.Fatalf("pack VAPT = %+v", pack.VAPT)
	}
}

func TestWriteThroughNeverFatalAndRestore(t *testing.T) {
	repo := newFakeRepo()
	e := NewEngine()
	e.AttachRepo(repo)
	if _, err := e.AppointDPO("t1", "ops", DPOInput{Name: "Ada", Email: "a@b.ng"}); err != nil {
		t.Fatal(err)
	}
	if len(repo.dpos) != 1 {
		t.Fatalf("write-through rows = %d, want 1", len(repo.dpos))
	}
	// A failing repo reports via persist.OnError and never breaks the
	// hot path.
	repo.fail = errors.New("db down")
	var persistErrs []error
	prev := persist.OnError
	persist.OnError = func(err error) { persistErrs = append(persistErrs, err) }
	defer func() { persist.OnError = prev }()
	if _, err := e.RegisterDPIA("t1", "ops", DPIAInput{
		Title: "A", Purpose: "B", Risk: RiskLow, ReviewDue: time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("write-through failure must not be fatal: %v", err)
	}
	if len(persistErrs) == 0 {
		t.Fatal("persist.OnError was not invoked for the failing repo")
	}
	repo.fail = nil

	// Restore into a fresh engine: DB-wins, ids continue without
	// collision.
	e2 := NewEngine()
	e2.AttachRepo(repo)
	if err := e2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !e2.Restored("t1") {
		t.Fatal("Restored must report true after Restore")
	}
	active, ok := e2.ActiveDPO("t1")
	if !ok {
		t.Fatal("restored engine lost the DPO")
	}
	next, err := e2.AppointDPO("t1", "ops", DPOInput{Name: "Bala", Email: "b@b.ng"})
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == active.ID {
		t.Fatalf("post-restore id %s collides with restored id", next.ID)
	}
	// Nil repo Restore is a no-op.
	e3 := NewEngine()
	if err := e3.Restore(context.Background(), "t1"); err != nil {
		t.Fatalf("nil-repo Restore: %v", err)
	}
}

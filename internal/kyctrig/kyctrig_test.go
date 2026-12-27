package kyctrig

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/aml"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/ekyc"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/kyb"
)

// testBus captures published envelopes for assertions.
type testBus struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (b *testBus) Publish(e events.Envelope) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.envs = append(b.envs, e)
}

func (b *testBus) topics() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, e := range b.envs {
		out = append(out, e.Topic)
	}
	return out
}

func newStack() (*Engine, *ekyc.Engine, *kyb.Engine, *casemgmt.Engine, *aml.Service, *testBus) {
	cases := casemgmt.New(nil)
	a := aml.NewService()
	ek := ekyc.New(nil, nil, cases)
	kb := kyb.New(a, cases)
	bus := &testBus{}
	eng := New(ek, kb, cases, a)
	eng.SetBus(bus)
	return eng, ek, kb, cases, a, bus
}

func TestMemberRegisteredOpensBasicSession(t *testing.T) {
	eng, ek, _, _, _, bus := newStack()
	trigs, err := eng.Process(Event{
		Type: EventMemberRegistered, TenantID: "t1",
		SubjectKind: "MEMBER", SubjectID: "prs-1",
	})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	tr := trigs[0]
	if tr.Action != ActionOpenEKYCSession || tr.Level != LevelBasic || tr.State != StateOpen {
		t.Fatalf("trigger = %+v", tr)
	}
	if tr.SessionID == "" {
		t.Fatal("no eKYC session opened")
	}
	s, err := ek.Get("t1", tr.SessionID)
	if err != nil || s.MemberID != "prs-1" || s.State != ekyc.StateDocumentCapture {
		t.Fatalf("session = %+v, %v", s, err)
	}
	// Notification event flowed onto the bus.
	found := false
	for _, tp := range bus.topics() {
		if tp == events.TopicVerificationTrigger {
			found = true
		}
	}
	if !found {
		t.Fatalf("no verification.trigger.opened event: %v", bus.topics())
	}
}

func TestProcessReplayIdempotent(t *testing.T) {
	eng, ek, _, _, _, bus := newStack()
	evt := Event{Type: EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: "prs-1"}
	first, err := eng.Process(evt)
	if err != nil {
		t.Fatal(err)
	}
	// Replay the identical event (at-least-once delivery): same trigger,
	// no second session, no second notification.
	second, err := eng.Process(evt)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 || second[0].ID != first[0].ID {
		t.Fatalf("replay opened new trigger: %+v vs %+v", second, first)
	}
	if n := len(ek.List("t1", "")); n != 1 {
		t.Fatalf("replay double-opened sessions: %d", n)
	}
	if n := len(bus.envs); n != 1 {
		t.Fatalf("replay re-published notification: %d", n)
	}
}

func TestMemberRegisteredSkipsWhenSessionActive(t *testing.T) {
	eng, ek, _, _, _, _ := newStack()
	ek.Start("t1", "prs-1", "member") // already in-flight
	trigs, err := eng.Process(Event{Type: EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: "prs-1"})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	if trigs[0].State != StateResolved {
		t.Fatalf("expected immediate resolve on active session, got %s", trigs[0].State)
	}
	if n := len(ek.List("t1", "")); n != 1 {
		t.Fatalf("double-opened sessions: %d", n)
	}
}

func TestEmployerRegisteredOpensKYBReview(t *testing.T) {
	eng, _, kb, _, _, bus := newStack()
	trigs, err := eng.Process(Event{
		Type: EventEmployerRegistered, TenantID: "t1",
		SubjectKind: "EMPLOYER", SubjectID: "emp-1",
		Name: "Acme Ltd", RCNumber: "RC123456",
	})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	tr := trigs[0]
	if tr.BusinessID == "" || tr.CaseID == "" {
		t.Fatalf("no KYB review/case: %+v", tr)
	}
	b, err := kb.Get("t1", tr.BusinessID)
	if err != nil {
		t.Fatal(err)
	}
	// No directors/UBOs/docs at registration ⇒ risk rules force review.
	if b.Status != kyb.StatusManualReview || b.CaseID == "" {
		t.Fatalf("business = %+v", b)
	}
	if len(bus.envs) == 0 {
		t.Fatal("no notification event")
	}
}

func TestEmployerRegisteredBadRCFailsVisible(t *testing.T) {
	eng, _, _, _, _, _ := newStack()
	trigs, err := eng.Process(Event{
		Type: EventEmployerRegistered, TenantID: "t1",
		SubjectKind: "EMPLOYER", SubjectID: "emp-1", RCNumber: "garbage",
	})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	// The trigger records the failure visibly — never silent.
	if trigs[0].BusinessID != "" {
		t.Fatalf("unexpected business on bad RC: %+v", trigs[0])
	}
}

func TestDeviceChangedFlagsActiveSession(t *testing.T) {
	eng, ek, _, _, _, _ := newStack()
	s := ek.Start("t1", "prs-1", "member")
	trigs, err := eng.Process(Event{
		Type: EventMemberDeviceChanged, TenantID: "t1",
		SubjectKind: "MEMBER", SubjectID: "prs-1",
		Dedup: "devhash1", Meta: map[string]string{"device_hash": "devhash1", "device_count": "2"},
	})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	if trigs[0].SessionID != s.ID {
		t.Fatalf("trigger not bound to active session: %+v", trigs[0])
	}
	got, _ := ek.Get("t1", s.ID)
	found := false
	for _, f := range got.RiskFlags {
		if f == "device_review" {
			found = true
		}
	}
	if !found || got.RiskScore < 10 {
		t.Fatalf("device_review flag missing: %+v", got.RiskFlags)
	}
}

func TestDeviceChangedOpensCaseWithoutSession(t *testing.T) {
	eng, _, _, cases, _, _ := newStack()
	trigs, err := eng.Process(Event{
		Type: EventMemberDeviceChanged, TenantID: "t1",
		SubjectKind: "MEMBER", SubjectID: "prs-9",
		Dedup: "devhash9", Meta: map[string]string{"device_hash": "devhash9"},
	})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	c, err := cases.Get("t1", trigs[0].CaseID)
	if err != nil || c.Type != casemgmt.TypeKYCReview || c.MemberID != "prs-9" {
		t.Fatalf("case = %+v, %v", c, err)
	}
}

func TestReactivatedOpensRefreshSession(t *testing.T) {
	eng, ek, _, _, _, _ := newStack()
	trigs, err := eng.Process(Event{
		Type: EventMemberReactivated, TenantID: "t1",
		SubjectKind: "MEMBER", SubjectID: "prs-2",
	})
	if err != nil || len(trigs) != 1 {
		t.Fatalf("Process = %v, %v", trigs, err)
	}
	if trigs[0].Level != LevelRefresh || trigs[0].SessionID == "" {
		t.Fatalf("trigger = %+v", trigs[0])
	}
	if _, err := ek.Get("t1", trigs[0].SessionID); err != nil {
		t.Fatal(err)
	}
}

func TestEmploymentChangedDedupesCase(t *testing.T) {
	eng, _, _, cases, _, _ := newStack()
	evt := Event{
		Type: EventEmploymentChanged, TenantID: "t1",
		SubjectKind: "MEMBER", SubjectID: "prs-3", Dedup: "emp-11",
	}
	first, err := eng.Process(evt)
	if err != nil {
		t.Fatal(err)
	}
	// A second employment event for the same member merges into the one
	// open review case (casemgmt duplicate-merge), never a second case.
	second, err := eng.Process(Event{
		Type: EventEmploymentChanged, TenantID: "t1",
		SubjectKind: "MEMBER", SubjectID: "prs-3", Dedup: "emp-12",
	})
	if err != nil {
		t.Fatal(err)
	}
	if second[0].ID == first[0].ID {
		t.Fatal("distinct events must be distinct triggers")
	}
	if second[0].CaseID != first[0].CaseID {
		t.Fatalf("employment cases not deduped: %s vs %s", second[0].CaseID, first[0].CaseID)
	}
	if n := len(cases.List("t1", casemgmt.Filter{})); n != 1 {
		t.Fatalf("case flood: %d cases", n)
	}
}

func TestAckResolveLifecycle(t *testing.T) {
	eng, _, _, _, _, _ := newStack()
	trigs, _ := eng.Process(Event{Type: EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: "prs-1"})
	id := trigs[0].ID

	acked, err := eng.Ack("t1", id, "staff-1", "triaging")
	if err != nil || acked.State != StateAcked || acked.AckedBy != "staff-1" {
		t.Fatalf("ack = %+v, %v", acked, err)
	}
	if again, err := eng.Ack("t1", id, "staff-2", ""); err != nil || again.AckedBy != "staff-1" {
		t.Fatalf("re-ack must be idempotent: %+v, %v", again, err)
	}
	res, err := eng.Resolve("t1", id, "staff-1", "verified manually")
	if err != nil || res.State != StateResolved || res.Resolution == "" {
		t.Fatalf("resolve = %+v, %v", res, err)
	}
	if _, err := eng.Ack("t1", id, "staff-1", ""); err != ErrBadTransition {
		t.Fatalf("ack after resolve = %v", err)
	}
	if _, err := eng.Ack("t1", "kt-missing", "s", ""); err != ErrNotFound {
		t.Fatalf("missing = %v", err)
	}
}

func TestResolveMemberVerification(t *testing.T) {
	eng, _, _, _, _, _ := newStack()
	trigs, _ := eng.Process(Event{Type: EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: "prs-1"})
	if n := eng.ResolveMemberVerification("t1", "prs-1", "kyctrig"); n != 1 {
		t.Fatalf("resolved %d", n)
	}
	got, _ := eng.Get("t1", trigs[0].ID)
	if got.State != StateResolved {
		t.Fatalf("state = %s", got.State)
	}
	if n := eng.ResolveMemberVerification("t1", "prs-1", "kyctrig"); n != 0 {
		t.Fatalf("double resolve: %d", n)
	}
}

func TestDocumentExpirySweep(t *testing.T) {
	cases := casemgmt.New(nil)
	ek := ekyc.New(expiringIntel{expiry: "2020-01-01"}, nil, cases)
	a := aml.NewService()
	kb := kyb.New(a, cases)
	eng := New(ek, kb, cases, a)
	eng.SetClock(func() time.Time { return time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC) })

	// A decided session whose document expired in 2020: the member was
	// verified but their identity document has since lapsed.
	s := ek.Start("t1", "prs-4", "member")
	if _, err := ek.SubmitDocument("t1", s.ID, "NIN_SLIP", "ref://1", "aW1hZ2U=", false, "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := ek.VerifyIdentity("t1", s.ID, "", "", "Member Four", "1990-01-01", "", "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := ek.SubmitBiometric("t1", s.ID, []string{"c2VsZmll"}, "member"); err != nil {
		t.Fatal(err)
	}
	dec, err := ek.Decide("t1", s.ID, "member")
	if err != nil {
		t.Fatal(err)
	}
	if dec.State != ekyc.StateDecided {
		t.Fatalf("session not decided: %+v", dec)
	}

	res := eng.RunDocumentExpirySweep("t1")
	if res.Scanned == 0 || res.Opened != 1 || len(res.TriggerIDs) != 1 {
		t.Fatalf("sweep = %+v", res)
	}
	tr, err := eng.Get("t1", res.TriggerIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if tr.Event != EventDocumentExpiring || tr.Action != ActionOpenEKYCSession || tr.Level != LevelRefresh {
		t.Fatalf("trigger = %+v", tr)
	}
	// A refresh session was opened for the member (the expired one is
	// decided, so no active session blocked it).
	if tr.SessionID == "" || tr.SessionID == s.ID {
		t.Fatalf("no new refresh session: %+v", tr)
	}
	// Re-run: dedup key (member, session, expiry) makes it a strict no-op.
	res2 := eng.RunDocumentExpirySweep("t1")
	if res2.Opened != 0 {
		t.Fatalf("second sweep not idempotent: %+v", res2)
	}
}

// expiringIntel is a DocIntel stub whose extract result carries a fixed
// expiry date.
type expiringIntel struct{ expiry string }

func (s expiringIntel) Enabled() bool { return true }
func (s expiringIntel) Extract(_ context.Context, _ string, _ bool) (ekyc.ExtractResult, error) {
	return ekyc.ExtractResult{Fields: map[string]string{"expiry_date": s.expiry}, Confidence: 0.95}, nil
}
func (s expiringIntel) Liveness(_ context.Context, _ []string) (ekyc.LivenessResult, error) {
	return ekyc.LivenessResult{Live: true, Score: 0.9}, nil
}
func (s expiringIntel) FaceCompare(_ context.Context, _, _ string) (ekyc.FaceCompareResult, error) {
	return ekyc.FaceCompareResult{Match: true, Score: 0.9}, nil
}
func (s expiringIntel) Health(_ context.Context) (ekyc.HealthResult, error) {
	return ekyc.HealthResult{OK: true}, nil
}

func TestKYBRescreenSweep(t *testing.T) {
	eng, _, kb, cases, a, bus := newStack()
	// Register a business with one clean director.
	b, err := kb.Submit("t1", "emp-1", "Acme Ltd", "RC123456", "",
		[]kyb.Person{{Name: "Jane Director", DOB: "1980-01-01"}},
		[]kyb.UBO{{Person: kyb.Person{Name: "Jane Director", DOB: "1980-01-01"}, OwnershipPct: 60}},
		[]string{"doc://cac"}, "staff")
	if err != nil || b.Status != kyb.StatusVerified {
		t.Fatalf("submit = %+v, %v", b, err)
	}
	// Sweep with unchanged lists: strict no-op.
	if res := eng.RunKYBRescreenSweep("t1"); res.Deltas != 0 || res.Opened != 0 || res.Scanned == 0 {
		t.Fatalf("clean sweep = %+v", res)
	}
	// The principal lands on a sanctions list: next sweep is a delta —
	// business REJECTED, AML_ALERT case, trigger, screening-flag event.
	a.LoadSanctions([][2]string{{"Jane Director", "1980-01-01"}})
	res := eng.RunKYBRescreenSweep("t1")
	if res.Deltas == 0 || res.Opened == 0 {
		t.Fatalf("delta sweep = %+v", res)
	}
	got, _ := kb.Get("t1", b.ID)
	if got.Status != kyb.StatusRejected {
		t.Fatalf("business not flagged: %+v", got)
	}
	if n := len(cases.List("t1", casemgmt.Filter{Type: []casemgmt.Type{casemgmt.TypeAMLAlert}})); n == 0 {
		t.Fatal("no AML alert case")
	}
	foundFlag := false
	for _, tp := range bus.topics() {
		if tp == events.TopicScreeningFlag {
			foundFlag = true
		}
	}
	if !foundFlag {
		t.Fatalf("no aml.screening.flagged event: %v", bus.topics())
	}
	// Re-run: the flag is on the business now, so the sweep is idempotent.
	if res2 := eng.RunKYBRescreenSweep("t1"); res2.Deltas != 0 || res2.Opened != 0 {
		t.Fatalf("second sweep not idempotent: %+v", res2)
	}
}

func TestRulesTableCoversDocumentedEvents(t *testing.T) {
	want := []string{
		EventMemberRegistered, EventEmployerRegistered, EventMemberDeviceChanged,
		EventMemberReactivated, EventEmploymentChanged, EventDocumentExpiring,
		EventKYBRescreenRequired,
	}
	for _, w := range want {
		if len(rulesFor(w)) == 0 {
			t.Fatalf("no rule for %s", w)
		}
	}
	// Unknown event types must fail visibly, never silently no-op.
	eng, _, _, _, _, _ := newStack()
	if _, err := eng.Process(Event{Type: "nope.unknown", TenantID: "t1", SubjectID: "x"}); err == nil {
		t.Fatal("unknown event type accepted")
	}
}

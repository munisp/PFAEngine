package main

// Wave 30 (Track B): end-to-end coverage of the KYC/KYB event-trigger
// framework wiring — direct hooks (member.registered, device first-seen),
// the bus bridge (reactivation, employment change, verification-completed
// queue drain), the member status view, the staff trigger queue, and the
// two scheduled sweeps.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/kyctrig"
	"github.com/munisp/pfaengine/internal/member"
)

// newKYCTestDeps builds the standard test deps plus the Wave-30 trigger
// stack wired to a test bus (mirrors main.go: one bus on every engine,
// bridge subscribed via subscribeEvents).
func newKYCTestDeps() (*deps, *events.Bus) {
	d := newTestDeps()
	d.kyctrig = kyctrig.New(d.ekyc, d.kyb, d.cases, d.aml)
	bus := events.NewBus()
	d.ekyc.SetBus(bus)
	d.kyctrig.SetBus(bus)
	d.members.SetBus(bus)
	d.retirees.SetBus(bus)
	d.subscribeEvents(bus)
	return d, bus
}

// busRecorder is a test consumer subscribed to the fanout — proves
// notification events actually flowed.
type busRecorder struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (b *busRecorder) record(e events.Envelope) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.envs = append(b.envs, e)
}

func (b *busRecorder) has(topic string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.envs {
		if e.Topic == topic {
			return true
		}
	}
	return false
}

func staffReq(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor", "ops-1")
	req.Header.Set("X-Actor-Role", "OPS")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// createMember auto-opens the basic eKYC session + trigger, and the
// notification event flows onto the bus.
func TestTriggerOnMemberRegistered(t *testing.T) {
	d, bus := newKYCTestDeps()
	rec := &busRecorder{}
	bus.Subscribe(events.TopicVerificationTrigger, rec.record)
	h := d.handler()

	rr := onboard(t, h, `{"full_name":"Trig Test","dob":"1990-01-01","nin":"33333333333","phone":"+2348333333333"}`)
	if rr.Code != 201 {
		t.Fatalf("onboard: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		MemberID string `json:"member_id"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	mid := created.MemberID

	// Consolidated status: one active basic session + one open trigger.
	rr = staffReq(t, h, "GET", "/api/v1/members/"+mid+"/verification/status", "")
	if rr.Code != 200 {
		t.Fatalf("status: %d %s", rr.Code, rr.Body.String())
	}
	var status struct {
		EKYC struct {
			Sessions []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"sessions"`
			ActiveSessionID string `json:"active_session_id"`
		} `json:"ekyc"`
		Triggers struct {
			Open []struct {
				ID     string `json:"id"`
				Action string `json:"action"`
				Level  string `json:"level"`
			} `json:"open"`
			ReVerificationDue bool `json:"re_verification_due"`
		} `json:"triggers"`
		Liveness struct {
			PairingRequiredAboveKobo int64 `json:"pairing_required_above_kobo"`
		} `json:"liveness"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.EKYC.ActiveSessionID == "" || len(status.EKYC.Sessions) != 1 {
		t.Fatalf("no auto-opened session: %s", rr.Body.String())
	}
	if len(status.Triggers.Open) != 1 || status.Triggers.Open[0].Action != kyctrig.ActionOpenEKYCSession ||
		status.Triggers.Open[0].Level != kyctrig.LevelBasic {
		t.Fatalf("triggers: %s", rr.Body.String())
	}
	if !status.Triggers.ReVerificationDue {
		t.Fatal("re_verification_due must be true with an open trigger")
	}
	if !rec.has(events.TopicVerificationTrigger) {
		t.Fatal("verification.trigger.opened never flowed onto the bus")
	}

	// Ops queue: staff lists + acks the trigger (idempotent re-ack).
	trigID := status.Triggers.Open[0].ID
	rr = staffReq(t, h, "GET", "/api/v1/ops/verification/triggers?state=OPEN&subject="+mid, "")
	if rr.Code != 200 {
		t.Fatalf("ops list: %d %s", rr.Code, rr.Body.String())
	}
	var queue struct {
		Triggers []struct {
			ID string `json:"id"`
		} `json:"triggers"`
		Total int `json:"total"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&queue); err != nil || queue.Total != 1 {
		t.Fatalf("queue: %v %s", err, rr.Body.String())
	}
	rr = staffReq(t, h, "POST", "/api/v1/ops/verification/triggers/"+trigID+"/ack", `{"note":"triaging"}`)
	if rr.Code != 200 {
		t.Fatalf("ack: %d %s", rr.Code, rr.Body.String())
	}
	var acked struct {
		State   string `json:"state"`
		AckedBy string `json:"acked_by"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&acked); err != nil || acked.State != "ACKED" || acked.AckedBy != "ops-1" {
		t.Fatalf("acked: %v %s", err, rr.Body.String())
	}
	rr = staffReq(t, h, "POST", "/api/v1/ops/verification/triggers/"+trigID+"/ack", `{"note":"again"}`)
	if rr.Code != 200 {
		t.Fatalf("re-ack must be idempotent: %d %s", rr.Code, rr.Body.String())
	}

	// A second member.registered for the same member (replay) opens
	// nothing new — and no second session exists.
	if _, err := d.kyctrig.Process(kyctrig.Event{
		Type: kyctrig.EventMemberRegistered, TenantID: "t1", SubjectKind: "MEMBER", SubjectID: mid,
	}); err != nil {
		t.Fatal(err)
	}
	if n := len(d.ekyc.List("t1", "")); n != 1 {
		t.Fatalf("replay double-opened sessions: %d", n)
	}
}

// Staff gate: the ops queue and ack are 403 without a staff role.
func TestOpsTriggersStaffGate(t *testing.T) {
	d, _ := newKYCTestDeps()
	h := d.handler()
	rr := do(t, h, "GET", "/api/v1/ops/verification/triggers", "t1", "")
	if rr.Code != 403 {
		t.Fatalf("list without role = %d", rr.Code)
	}
	rr = do(t, h, "POST", "/api/v1/ops/verification/triggers/kt-x/ack", "t1", `{}`)
	if rr.Code != 403 {
		t.Fatalf("ack without role = %d", rr.Code)
	}
	rr = doJob(t, h, "/api/v1/jobs/verification-doc-expiry", "")
	if rr.Code != 403 {
		t.Fatalf("doc-expiry job without role = %d", rr.Code)
	}
	rr = doJob(t, h, "/api/v1/jobs/kyb-rescreen", "")
	if rr.Code != 403 {
		t.Fatalf("kyb-rescreen job without role = %d", rr.Code)
	}
}

// Queue drain: a completed verification resolves the member's open
// session triggers via the kyc.verified bridge.
func TestTriggerResolvesOnVerified(t *testing.T) {
	d, bus := newKYCTestDeps()
	h := d.handler()
	rr := onboard(t, h, `{"full_name":"Drain Test","dob":"1990-01-01","nin":"44444444444","phone":"+2348444444444"}`)
	if rr.Code != 201 {
		t.Fatalf("onboard: %d", rr.Code)
	}
	var created struct {
		MemberID string `json:"member_id"`
	}
	_ = json.NewDecoder(rr.Body).Decode(&created)
	mid := created.MemberID

	// Drive the auto-opened session to a verified decision (sidecar
	// disabled ⇒ manual review, then staff approve).
	sess, ok := d.ekyc.ActiveForMember("t1", mid)
	if !ok {
		t.Fatal("no active session after onboard")
	}
	if _, err := d.ekyc.SubmitDocument("t1", sess.ID, "NIN_SLIP", "ref://1", "", false, "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ekyc.VerifyIdentity("t1", sess.ID, "", "", "Drain Test", "1990-01-01", "", "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ekyc.SubmitBiometric("t1", sess.ID, []string{"c2VsZmll"}, "member"); err != nil {
		t.Fatal(err)
	}
	dec, err := d.ekyc.Decide("t1", sess.ID, "member")
	if err != nil {
		t.Fatal(err)
	}
	if dec.Decision != "MANUAL_REVIEW" { // fail-closed: sidecar disabled
		t.Fatalf("decision = %s", dec.Decision)
	}
	if _, err := d.ekyc.Override("t1", sess.ID, true, "ops-1", "docs confirmed"); err != nil {
		t.Fatal(err)
	}
	// The override emitted kyc.verified; the bridge resolved the trigger.
	trigs := d.kyctrig.List("t1", "", mid)
	if len(trigs) != 1 || trigs[0].State != kyctrig.StateResolved {
		t.Fatalf("trigger not resolved by kyc.verified: %+v", trigs)
	}
	_ = bus
}

// Reactivation bridge: a retiree completing liveness from SUSPENDED fires
// member.reactivated → refresh eKYC session.
func TestTriggerOnReactivation(t *testing.T) {
	d, bus := newKYCTestDeps()
	h := d.handler()
	rr := onboard(t, h, `{"full_name":"Retiree Test","dob":"1955-01-01","nin":"55555555555","phone":"+2348555555555"}`)
	if rr.Code != 201 {
		t.Fatalf("onboard: %d", rr.Code)
	}
	var created struct {
		MemberID string `json:"member_id"`
	}
	_ = json.NewDecoder(rr.Body).Decode(&created)
	mid := created.MemberID

	rsa, err := d.members.OpenRSA("t1", mid, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	// Enroll the retiree suspended (past grace), then complete liveness:
	// the register emits retiree.liveness.completed with prior_status.
	now := time.Now().UTC()
	d.retirees.Enroll("t1", rsa.ID, 100000, "bank-1", now.AddDate(-2, 0, 0))
	d.retirees.Campaign("t1", now) // past grace ⇒ SUSPENDED
	// Resolve the onboarding session first so the reactivation trigger
	// opens a NEW refresh session.
	sess, _ := d.ekyc.ActiveForMember("t1", mid)
	d.ekyc.SubmitDocument("t1", sess.ID, "NIN_SLIP", "ref://1", "", false, "member")
	d.ekyc.VerifyIdentity("t1", sess.ID, "", "", "Retiree Test", "1955-01-01", "", "member")
	d.ekyc.SubmitBiometric("t1", sess.ID, []string{"c2VsZmll"}, "member")
	dec, _ := d.ekyc.Decide("t1", sess.ID, "member")
	if dec.Decision == "MANUAL_REVIEW" {
		d.ekyc.Override("t1", sess.ID, true, "ops-1", "verified")
	}

	if !d.retirees.RecordLiveness(rsa.ID, now) {
		t.Fatal("RecordLiveness failed")
	}
	_ = bus // the bridge fired through the fanout subscribed in newKYCTestDeps
	trigs := d.kyctrig.List("t1", kyctrig.StateOpen, mid)
	var refresh *kyctrig.Trigger
	for i := range trigs {
		if trigs[i].Event == kyctrig.EventMemberReactivated {
			refresh = &trigs[i]
		}
	}
	if refresh == nil || refresh.Level != kyctrig.LevelRefresh || refresh.SessionID == "" {
		t.Fatalf("no reactivation refresh trigger: %+v", trigs)
	}
	if refresh.SessionID == sess.ID {
		t.Fatal("reactivation must open a new session, not reuse the decided one")
	}
}

// Employment bridge: AddEmployment publishes employment.changed, which
// the bridge turns into a verification-refresh case (deduped).
func TestTriggerOnEmploymentChanged(t *testing.T) {
	d, _ := newKYCTestDeps()
	h := d.handler()
	rr := onboard(t, h, `{"full_name":"Emp Test","dob":"1990-01-01","nin":"66666666666","phone":"+2348666666666"}`)
	if rr.Code != 201 {
		t.Fatalf("onboard: %d", rr.Code)
	}
	var created struct {
		MemberID string `json:"member_id"`
	}
	_ = json.NewDecoder(rr.Body).Decode(&created)
	mid := created.MemberID
	rsa, err := d.members.OpenRSA("t1", mid, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.members.AddEmployment(rsa.ID, member.Employment{EmployerID: "emp-1", From: "2026-01-01"}); err != nil {
		t.Fatal(err)
	}
	trigs := d.kyctrig.List("t1", "", mid)
	var emp *kyctrig.Trigger
	for i := range trigs {
		if trigs[i].Event == kyctrig.EventEmploymentChanged {
			emp = &trigs[i]
		}
	}
	if emp == nil || emp.CaseID == "" {
		t.Fatalf("no employment trigger/case: %+v", trigs)
	}
	// A second employment record merges into the same review case.
	if err := d.members.AddEmployment(rsa.ID, member.Employment{EmployerID: "emp-2", From: "2026-06-01"}); err != nil {
		t.Fatal(err)
	}
	trigs2 := d.kyctrig.List("t1", "", mid)
	cases := map[string]int{}
	for _, tr := range trigs2 {
		if tr.Event == kyctrig.EventEmploymentChanged {
			cases[tr.CaseID]++
		}
	}
	if len(cases) != 1 {
		t.Fatalf("employment cases not deduped: %+v", cases)
	}
}

// Job routes: both sweeps run through the staff job surface and record
// the run envelope.
func TestSweepJobs(t *testing.T) {
	d, _ := newKYCTestDeps()
	h := d.handler()

	rr := doJob(t, h, "/api/v1/jobs/verification-doc-expiry", "OPS")
	if rr.Code != 200 {
		t.Fatalf("doc-expiry job: %d %s", rr.Code, rr.Body.String())
	}
	var env struct {
		Job     string          `json:"job"`
		Summary json.RawMessage `json:"summary"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&env); err != nil || env.Job != "verification-doc-expiry" {
		t.Fatalf("envelope: %s", rr.Body.String())
	}

	rr = doJob(t, h, "/api/v1/jobs/kyb-rescreen", "OPS")
	if rr.Code != 200 {
		t.Fatalf("kyb-rescreen job: %d %s", rr.Code, rr.Body.String())
	}
	if err := json.NewDecoder(rr.Body).Decode(&env); err != nil || env.Job != "kyb-rescreen" {
		t.Fatalf("envelope: %s", rr.Body.String())
	}
}

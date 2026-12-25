package main

// Wave 10 Track A route tests: the durable APA KPI surface
// (routes_agents.go + agents_aum.go). Staff-gating on verified claims,
// ref idempotency, one-assessment-per-(agent, period), and the
// AUM-attributed management-fee base (ledger journal scan ->
// ENROLMENT-link attribution -> fees over the quarter window).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

func agentsReq(t *testing.T, h http.Handler, method, path, tenant, body, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, tenant)
	if role != "" {
		req.Header.Set("X-Actor", "ops-1")
		req.Header.Set("X-Actor-Role", role)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func newAgentDeps() *deps {
	d := newTestDeps()
	d.agents = agents.NewEngine()
	return d
}

func TestAgentsActivityRoute(t *testing.T) {
	d := newAgentDeps()
	h := d.handler()
	ag := d.agents.Accredit("t1", "Field Agent", "0801", "LA", 250, time.Now())
	base := "/api/v1/agents/" + ag.ID

	// Staff-gated: members cannot record activity.
	rr := agentsReq(t, h, http.MethodPost, base+"/activity", "t1",
		`{"member_id":"m-1","kind":"ENROLMENT"}`, "MEMBER")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member status = %d, want 403", rr.Code)
	}
	// ENROLMENT attribution link; idempotent by ref.
	body := `{"member_id":"m-1","kind":"ENROLMENT","ref":"r-1"}`
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1", body, "STAFF")
	if rr.Code != http.StatusCreated {
		t.Fatalf("enrolment status = %d (%s)", rr.Code, rr.Body.String())
	}
	var first agents.Activity
	if err := json.Unmarshal(rr.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1", body, "STAFF")
	var dup agents.Activity
	if err := json.Unmarshal(rr.Body.Bytes(), &dup); err != nil || dup.ID != first.ID {
		t.Fatalf("idempotent repeat = %+v, %v (want %s)", dup, err, first.ID)
	}
	// CONTRIBUTION on the mobilised member; kind is case-insensitive.
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1",
		`{"member_id":"m-1","kind":"contribution","amount_kobo":500000,"ref":"r-2"}`, "OPS")
	if rr.Code != http.StatusCreated {
		t.Fatalf("contribution status = %d (%s)", rr.Code, rr.Body.String())
	}
	// A member the agent never mobilised is rejected (book integrity).
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1",
		`{"member_id":"m-2","kind":"CONTRIBUTION","amount_kobo":100}`, "STAFF")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unmobilised status = %d, want 422", rr.Code)
	}
	// Unknown agent -> 422.
	rr = agentsReq(t, h, http.MethodPost, "/api/v1/agents/agt-999999/activity", "t1",
		`{"member_id":"m-1","kind":"ENROLMENT"}`, "STAFF")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown agent status = %d, want 422", rr.Code)
	}
	// Missing kind -> 400.
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1", `{"member_id":"m-1"}`, "STAFF")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing kind status = %d, want 400", rr.Code)
	}
}

func TestAgentsAssessRoute(t *testing.T) {
	d := newAgentDeps()
	h := d.handler()
	ag := d.agents.Accredit("t1", "Field Agent", "0801", "LA", 250, time.Now())
	base := "/api/v1/agents/" + ag.ID

	// Explicit management-fee base: Band C floor (no enrolments) ->
	// 0.50x multiplier, no bonus.
	rr := agentsReq(t, h, http.MethodPost, base+"/assess", "t1",
		`{"period":"2026-Q4","management_fees_kobo":100000000}`, "STAFF")
	if rr.Code != http.StatusCreated {
		t.Fatalf("assess status = %d (%s)", rr.Code, rr.Body.String())
	}
	var asm agents.KPIAssessment
	if err := json.Unmarshal(rr.Body.Bytes(), &asm); err != nil {
		t.Fatal(err)
	}
	if asm.Band != agents.BandC || asm.MultiplierBps != agents.MultiplierBandC || asm.BonusPct != 0 {
		t.Fatalf("assessment = %+v", asm)
	}
	// One assessment per (agent, period): the repeat is a 409 carrying
	// the stored assessment.
	rr = agentsReq(t, h, http.MethodPost, base+"/assess", "t1",
		`{"period":"2026-Q4","management_fees_kobo":1}`, "STAFF")
	if rr.Code != http.StatusConflict {
		t.Fatalf("repeat assess status = %d, want 409 (%s)", rr.Code, rr.Body.String())
	}
	// Bad period -> 422.
	rr = agentsReq(t, h, http.MethodPost, base+"/assess", "t1", `{"period":"2026-11"}`, "STAFF")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad period status = %d, want 422", rr.Code)
	}
	// The listing reads the assessed row back (in-memory engine path —
	// agentRepo is nil in tests).
	rr = agentsReq(t, h, http.MethodGet, "/api/v1/agents/assessments?agent_id="+ag.ID, "t1", "", "STAFF")
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d", rr.Code)
	}
	var list struct {
		Assessments []agents.KPIAssessment `json:"assessments"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Assessments) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	// Wave 11: the listed assessment carries the full detail (management-
	// fee base here; the observation detail persisted via 0023 on the
	// repo path) — a restart-restore serves complete assessments.
	if got := list.Assessments[0]; got.ManagementFeesKobo != money.NGN(1000000) ||
		got.Band != agents.BandC || got.Period != "2026-Q4" {
		t.Fatalf("listed assessment = %+v", got)
	}
	// Additive JSON contract: the observation detail keys are present in
	// the payload (no renames/removals against the Wave-10 shape).
	var raw struct {
		Assessments []map[string]any `json:"assessments"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil || len(raw.Assessments) != 1 {
		t.Fatalf("raw list = %v, %v", raw, err)
	}
	obs, ok := raw.Assessments[0]["observation"].(map[string]any)
	if !ok {
		t.Fatalf("observation missing: %v", raw.Assessments[0])
	}
	for _, k := range []string{"eligible_base", "contributors", "mobilised_kobo"} {
		if _, ok := obs[k]; !ok {
			t.Fatalf("observation.%s missing: %v", k, obs)
		}
	}
	// bonus_gated/hard_gated stay omitempty (Wave-10 contract): they are
	// absent here because this assessment is not gated.
	for _, k := range []string{"management_fees_kobo", "bonus_kobo"} {
		if _, ok := raw.Assessments[0][k]; !ok {
			t.Fatalf("assessment.%s missing: %v", k, raw.Assessments[0])
		}
	}
	rr = agentsReq(t, h, http.MethodGet, "/api/v1/agents/assessments?period=2027-Q1", "t1", "", "STAFF")
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Assessments) != 0 {
		t.Fatalf("period filter = %+v, %v", list, err)
	}
	// Staff-gated read.
	rr = agentsReq(t, h, http.MethodGet, "/api/v1/agents/assessments", "t1", "", "MEMBER")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member list status = %d, want 403", rr.Code)
	}
}

// TestAgentsAssessAUMHook exercises the AUM attribution hook: a member
// balance posted to the ledger attributes to the enrolling agent and
// derives the management-fee base when the assess body carries no
// explicit management_fees_kobo.
func TestAgentsAssessAUMHook(t *testing.T) {
	d := newAgentDeps()
	h := d.handler()
	ag := d.agents.Accredit("t1", "Field Agent", "0801", "LA", 250, time.Now())
	p := d.members.CreatePerson("t1", "Ada Lovelace", "1990-01-01", "0803", "ada@example.com")
	d.openMemberAccounts("t1", p.ID)
	aum := money.NGN(3650000)
	if _, err := d.ledger.Post("t1", "seed AUM", "contrib:seed-1", []ledger.Posting{
		{AccountID: "custody-cash", Debit: aum},
		{AccountID: rsaAccount(p.ID), Credit: aum},
	}); err != nil {
		t.Fatal(err)
	}
	// Attribute the member's AUM to the agent via the ENROLMENT link.
	rr := agentsReq(t, h, http.MethodPost, "/api/v1/agents/"+ag.ID+"/activity", "t1",
		`{"member_id":"`+p.ID+`","kind":"ENROLMENT","ref":"link-1"}`, "STAFF")
	if rr.Code != http.StatusCreated {
		t.Fatalf("enrolment status = %d (%s)", rr.Code, rr.Body.String())
	}
	// 2026-Q4 = 92 days; at the default 100 bps the management-fee base
	// is 365000000 x 100/(10000x365) x 92 = 920,000 kobo.
	rr = agentsReq(t, h, http.MethodPost, "/api/v1/agents/"+ag.ID+"/assess", "t1",
		`{"period":"2026-Q4"}`, "STAFF")
	if rr.Code != http.StatusCreated {
		t.Fatalf("assess status = %d (%s)", rr.Code, rr.Body.String())
	}
	var asm agents.KPIAssessment
	if err := json.Unmarshal(rr.Body.Bytes(), &asm); err != nil {
		t.Fatal(err)
	}
	if asm.ManagementFeesKobo != money.Kobo(920000) {
		t.Fatalf("AUM-derived management fees = %d, want 920000", asm.ManagementFeesKobo)
	}
}

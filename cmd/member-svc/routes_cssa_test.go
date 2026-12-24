package main

// Wave 10 (Track B): CSSA policy routes + breach job + the Wave-8
// awareness-campaign route. Unique tenant ids keep the tests robust
// against shared-DB cross-track runs (engines are in-memory here, the
// audit store is process-local, and the tenant header scopes everything).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/regfile"
)

// newCSSATestDeps builds the standard test deps and attaches the engines
// the Wave-10 routes need (main() wires them; the shared test helper
// predates them).
func newCSSATestDeps() *deps {
	d := newTestDeps()
	d.regfile = regfile.NewEngine()
	d.notify = notify.NewService(&notify.MockSender{})
	return d
}

// cssaTenant returns a per-test tenant id so concurrent cross-track runs
// against a shared database never observe each other's rows.
func cssaTenant(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// doRole performs a request with the legacy dev-mode actor role header.
func doRole(t *testing.T, h http.Handler, method, path, tenant, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, tenant)
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// TestCSSARouteLifecycle covers register → list (+filters) → review →
// next-cycle scheduling, plus 404 on an unknown policy.
func TestCSSARouteLifecycle(t *testing.T) {
	h := newCSSATestDeps().handler()
	tenant := cssaTenant("cssa-life")

	// Relative times (the shared-DB wall clock moves): approval 6 months
	// ago => the annual review is 6 months out, not yet overdue.
	now := time.Now().UTC()
	approved := now.AddDate(0, -6, 0)
	rr := doRole(t, h, http.MethodPost, "/api/v1/regfile/cssa", tenant, "STAFF",
		`{"category":"ICT","counterparty":"LPFO Shared Services Ltd","board_approved_at":"`+approved.Format(time.RFC3339Nano)+`"}`)
	if rr.Code != 201 {
		t.Fatalf("register status = %d (%s)", rr.Code, rr.Body.String())
	}
	var reg struct {
		Policy       regfile.CSSAPolicy `json:"policy"`
		ReviewFiling regfile.Filing     `json:"review_filing"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	if reg.Policy.ID == "" || reg.Policy.Category != regfile.CSSACategoryICT {
		t.Fatalf("policy = %+v", reg.Policy)
	}
	if reg.ReviewFiling.Kind != regfile.FilingCSSAReview || reg.ReviewFiling.Period != reg.Policy.ID {
		t.Fatalf("review filing = %+v", reg.ReviewFiling)
	}
	if want := approved.AddDate(1, 0, 0); !reg.Policy.ReviewDue().Equal(want) {
		t.Fatalf("review due = %s, want %s", reg.Policy.ReviewDue(), want)
	}

	// List: unfiltered, category filter (miss), category filter (hit).
	rr = doRole(t, h, http.MethodGet, "/api/v1/regfile/cssa", tenant, "STAFF", "")
	var list struct {
		Policies []regfile.CSSAPolicy `json:"policies"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Policies) != 1 {
		t.Fatalf("list = %s", rr.Body.String())
	}
	rr = doRole(t, h, http.MethodGet, "/api/v1/regfile/cssa?category=HR", tenant, "STAFF", "")
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Policies) != 0 {
		t.Fatalf("category=HR list = %s", rr.Body.String())
	}
	rr = doRole(t, h, http.MethodGet, "/api/v1/regfile/cssa?category=ICT&overdue=true", tenant, "STAFF", "")
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Policies) != 0 {
		t.Fatalf("overdue list must be empty before the deadline: %s", rr.Body.String())
	}

	// Validation: bad category and missing counterparty are rejected.
	rr = doRole(t, h, http.MethodPost, "/api/v1/regfile/cssa", tenant, "STAFF",
		`{"category":"WRONG","counterparty":"X Ltd"}`)
	if rr.Code != 422 {
		t.Fatalf("bad category status = %d, want 422", rr.Code)
	}
	rr = doRole(t, h, http.MethodPost, "/api/v1/regfile/cssa", tenant, "STAFF",
		`{"category":"HR"}`)
	if rr.Code != 422 {
		t.Fatalf("missing counterparty status = %d, want 422", rr.Code)
	}

	// Review: advances the cycle and schedules the next annual deadline.
	reviewed := now.AddDate(0, 0, -1)
	rr = doRole(t, h, http.MethodPost, "/api/v1/regfile/cssa/"+reg.Policy.ID+"/review", tenant, "STAFF",
		`{"reviewed_at":"`+reviewed.Format(time.RFC3339Nano)+`"}`)
	if rr.Code != 200 {
		t.Fatalf("review status = %d (%s)", rr.Code, rr.Body.String())
	}
	var rev struct {
		Policy           regfile.CSSAPolicy `json:"policy"`
		NextReviewFiling regfile.Filing     `json:"next_review_filing"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &rev); err != nil {
		t.Fatal(err)
	}
	if rev.Policy.LastReviewAt == nil || !rev.Policy.LastReviewAt.Equal(reviewed) {
		t.Fatalf("review stamp missing: %+v", rev.Policy)
	}
	if want := reviewed.AddDate(1, 0, 0); !rev.NextReviewFiling.DueDate.Equal(want) {
		t.Fatalf("next review due = %s, want %s", rev.NextReviewFiling.DueDate, want)
	}

	// Unknown policy -> 404.
	rr = doRole(t, h, http.MethodPost, "/api/v1/regfile/cssa/cssa-999999/review", tenant, "STAFF", "")
	if rr.Code != 404 {
		t.Fatalf("unknown policy status = %d, want 404", rr.Code)
	}
}

// TestCSSARoutesStaffGated: every CSSA route requires a staff role.
func TestCSSARoutesStaffGated(t *testing.T) {
	h := newCSSATestDeps().handler()
	tenant := cssaTenant("cssa-gate")
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodPost, "/api/v1/regfile/cssa"},
		{http.MethodGet, "/api/v1/regfile/cssa"},
		{http.MethodPost, "/api/v1/regfile/cssa/cssa-000001/review"},
		{http.MethodPost, "/api/v1/jobs/cssa-breaches"},
		{http.MethodPost, "/api/v1/tenants/" + tenant + "/retirees/awareness-campaign"},
	} {
		rr := doRole(t, h, tc.method, tc.path, tenant, "", "{}")
		if rr.Code != 403 {
			t.Fatalf("%s %s without role: status = %d, want 403", tc.method, tc.path, rr.Code)
		}
		rr = doRole(t, h, tc.method, tc.path, tenant, "MEMBER", "{}")
		if rr.Code != 403 {
			t.Fatalf("%s %s with MEMBER role: status = %d, want 403", tc.method, tc.path, rr.Code)
		}
	}
}

// TestJobCSSABreachesRoute: an overdue annual review is reported and
// mirrored into the audit chain; recording the review clears the breach.
func TestJobCSSABreachesRoute(t *testing.T) {
	d := newCSSATestDeps()
	h := d.handler()
	tenant := cssaTenant("cssa-job")
	overdue := time.Now().UTC().AddDate(-1, -1, 0) // board approval 13 months ago
	p, _, err := d.regfile.RegisterCSSA(tenant, regfile.CSSACategoryLegal, "Group Legal Ltd", overdue)
	if err != nil {
		t.Fatal(err)
	}
	// A second, current policy must NOT breach.
	if _, _, err := d.regfile.RegisterCSSA(tenant, regfile.CSSACategoryHR, "Group HR Ltd", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	rr := doRole(t, h, http.MethodPost, "/api/v1/jobs/cssa-breaches", tenant, "STAFF", "")
	env := decodeJob(t, rr)
	if env.Job != "cssa-breaches" {
		t.Fatalf("envelope = %+v", env)
	}
	var sum struct {
		Policies     int `json:"policies"`
		BreachCount  int `json:"breach_count"`
		AuditMirrors int `json:"audit_mirrors"`
		Breaches     []struct {
			Rule     string `json:"rule"`
			PolicyID string `json:"policy_id"`
		} `json:"breaches"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Policies != 2 || sum.BreachCount != 1 || sum.AuditMirrors != 1 {
		t.Fatalf("summary = %s", string(env.Summary))
	}
	if sum.Breaches[0].Rule != regfile.RuleCSSAReviewOverdue || sum.Breaches[0].PolicyID != p.ID {
		t.Fatalf("breach = %+v", sum.Breaches[0])
	}
	// Audit-chain mirror (NFR-05) uses the domain-contract action.
	found := false
	for _, e := range d.audit.Events() {
		if e.TenantID == tenant && e.Action == regfile.AuditActionCSSAReviewOverdue && e.EntityID == p.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("no %s audit record for %s", regfile.AuditActionCSSAReviewOverdue, p.ID)
	}

	// Recording the review (via the staff route) clears the breach.
	rr = doRole(t, h, http.MethodPost, "/api/v1/regfile/cssa/"+p.ID+"/review", tenant, "STAFF", "")
	if rr.Code != 200 {
		t.Fatalf("review status = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doRole(t, h, http.MethodPost, "/api/v1/jobs/cssa-breaches", tenant, "STAFF", "")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.BreachCount != 0 {
		t.Fatalf("breach must clear after review: %s", string(env.Summary))
	}
}

// TestAwarenessCampaignRoute covers the happy path (>=30-day lead), the
// fail-closed <30-day rejection, and the path/header tenant mismatch.
func TestAwarenessCampaignRoute(t *testing.T) {
	d := newCSSATestDeps()
	h := d.handler()
	tenant := cssaTenant("cssa-camp")
	now := time.Now().UTC()
	d.retirees.Enroll(tenant, "rsa-1", money.NGN(250000), "bank-1", now)
	if !d.retirees.RegisterTwoFactor("rsa-1", "+2348000000001", "r1@example.com", now) {
		t.Fatal("2FA registration failed")
	}

	// <30-day lead time: fail-closed 422.
	start := now.AddDate(0, 0, 10).Format(time.RFC3339)
	rr := doRole(t, h, http.MethodPost, "/api/v1/tenants/"+tenant+"/retirees/awareness-campaign",
		tenant, "STAFF", `{"exercise_start":"`+start+`"}`)
	if rr.Code != 422 {
		t.Fatalf("short lead status = %d (%s), want 422", rr.Code, rr.Body.String())
	}

	// >=30-day lead: campaign generated with SMS/email/WhatsApp deliveries
	// plus the radio/web placeholder channels.
	start = now.AddDate(0, 0, 45).Format(time.RFC3339)
	rr = doRole(t, h, http.MethodPost, "/api/v1/tenants/"+tenant+"/retirees/awareness-campaign",
		tenant, "STAFF", `{"exercise_start":"`+start+`"}`)
	if rr.Code != 201 {
		t.Fatalf("campaign status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Campaign struct {
			ID               string `json:"id"`
			TenantID         string `json:"tenant_id"`
			RetireesTargeted int    `json:"retirees_targeted"`
			Channels         []struct {
				Channel     string   `json:"channel"`
				Placeholder bool     `json:"placeholder"`
				Deliveries  []string `json:"deliveries"`
			} `json:"channels"`
		} `json:"campaign"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	c := out.Campaign
	if c.ID == "" || c.TenantID != tenant || c.RetireesTargeted != 1 {
		t.Fatalf("campaign = %+v", c)
	}
	if len(c.Channels) != 5 {
		t.Fatalf("channels = %+v", c.Channels)
	}
	seen := map[string]bool{}
	for _, ch := range c.Channels {
		seen[ch.Channel] = true
		switch ch.Channel {
		case "SMS", "EMAIL", "WHATSAPP":
			if ch.Placeholder || len(ch.Deliveries) != 1 {
				t.Fatalf("%s channel must carry one delivery: %+v", ch.Channel, ch)
			}
		case "RADIO", "WEB":
			if !ch.Placeholder {
				t.Fatalf("%s channel must be a placeholder: %+v", ch.Channel, ch)
			}
		}
	}
	for _, want := range []string{"SMS", "EMAIL", "WHATSAPP", "RADIO", "WEB"} {
		if !seen[want] {
			t.Fatalf("channel %s missing: %+v", want, c.Channels)
		}
	}

	// Path tenant must match the X-Tenant-ID header tenant.
	rr = doRole(t, h, http.MethodPost, "/api/v1/tenants/other-tenant/retirees/awareness-campaign",
		tenant, "STAFF", `{"exercise_start":"`+start+`"}`)
	if rr.Code != 403 {
		t.Fatalf("tenant mismatch status = %d, want 403", rr.Code)
	}
}

// TestAwarenessCampaignNotifyUnconfigured: no notify service -> fail-closed
// 503 (the engine never records an under-delivered campaign as complete).
func TestAwarenessCampaignNotifyUnconfigured(t *testing.T) {
	d := newCSSATestDeps()
	d.notify = nil
	h := d.handler()
	tenant := cssaTenant("cssa-nonotify")
	start := time.Now().UTC().AddDate(0, 0, 45).Format(time.RFC3339)
	rr := doRole(t, h, http.MethodPost, "/api/v1/tenants/"+tenant+"/retirees/awareness-campaign",
		tenant, "STAFF", `{"exercise_start":"`+start+`"}`)
	if rr.Code != 503 {
		t.Fatalf("status = %d (%s), want 503", rr.Code, rr.Body.String())
	}
}

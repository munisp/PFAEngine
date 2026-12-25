package main

// Wave 12 (Track B) group-life expiry sweep job: transitions, WORM audit
// mirrors (policy expiry + employer compliance degradation), notify
// dispatch, renewal window, idempotency and staff gating.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/notify"
)

// registerGLPolicy seeds one ACTIVE policy in the sweep engine's register
// (the route-side register lives in employer-portal; the job consumes the
// shared engine state).
func registerGLPolicy(t *testing.T, eng *grouplife.Engine, tenant, employerID string, expiresOn time.Time) grouplife.Policy {
	t.Helper()
	p, _, err := eng.RegisterPolicy(tenant, grouplife.RegisterPolicyInput{
		EmployerID: employerID, InsurerName: "Leadway Assurance",
		PolicyNumber: "GL-" + employerID, CoverageKobo: money.NGN(360_000_000),
		PremiumKobo: money.NGN(1_200_000), EmployeesCovered: 42,
		StartsOn: expiresOn.AddDate(-1, 0, 0), ExpiresOn: expiresOn,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestJobGroupLifeSweepRoute(t *testing.T) {
	d := newTestDeps()
	d.notify = notify.NewService(&notify.MockSender{})
	h := d.handler()
	eng := groupLifeEngine()
	now := time.Now().UTC()

	// Lapsed policy (expired yesterday) — the sweep flips it EXPIRED.
	lapsed := registerGLPolicy(t, eng, "t1", "emp-gl-lapsed", now.AddDate(0, 0, -1))
	// Live policy expiring in 10 days — renewal window only.
	renewal := registerGLPolicy(t, eng, "t1", "emp-gl-renewal", now.AddDate(0, 0, 10))
	// Live policy far from expiry — untouched.
	registerGLPolicy(t, eng, "t1", "emp-gl-live", now.AddDate(1, 0, 0))

	rr := doJob(t, h, "/api/v1/jobs/group-life-sweep", "STAFF")
	env := decodeJob(t, rr)
	if env.Job != "group-life-sweep" || env.StartedAt.IsZero() {
		t.Fatalf("envelope = %+v", env)
	}
	var sum struct {
		ExpiredCount      int `json:"expired_count"`
		RenewalsDueCount  int `json:"renewals_due_count"`
		RenewalWindowDays int `json:"renewal_window_days"`
		AuditMirrors      int `json:"audit_mirrors"`
		Notified          int `json:"notified"`
		NotifyFailed      int `json:"notify_failed"`
		Expired           []struct {
			PolicyID   string `json:"policy_id"`
			EmployerID string `json:"employer_id"`
		} `json:"expired"`
		RenewalsDue []struct {
			PolicyID string `json:"policy_id"`
		} `json:"renewals_due"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.ExpiredCount != 1 || len(sum.Expired) != 1 || sum.Expired[0].PolicyID != lapsed.ID {
		t.Fatalf("expired = %+v", sum)
	}
	if sum.RenewalsDueCount != 1 || len(sum.RenewalsDue) != 1 || sum.RenewalsDue[0].PolicyID != renewal.ID {
		t.Fatalf("renewals = %+v", sum)
	}
	if sum.RenewalWindowDays != 30 {
		t.Fatalf("renewal window = %d", sum.RenewalWindowDays)
	}
	// Two audit mirrors per expired policy (policy_expired +
	// employer.compliance_degraded).
	if sum.AuditMirrors != 2 {
		t.Fatalf("audit mirrors = %d", sum.AuditMirrors)
	}
	if sum.Notified != 2 || sum.NotifyFailed != 0 { // expired + renewal alarms
		t.Fatalf("notify = %+v", sum)
	}

	// Engine state: lapsed is EXPIRED, renewal/live stay ACTIVE.
	if cur, ok := eng.Current("t1", "emp-gl-lapsed"); ok {
		t.Fatalf("lapsed policy still ACTIVE: %+v", cur)
	}
	if _, ok := eng.Current("t1", "emp-gl-renewal"); !ok {
		t.Fatal("renewal policy must stay ACTIVE")
	}

	// Audit chain carries the compliance effect for the affected employer.
	var foundExpiry, foundDegrade bool
	for _, e := range d.audit.Events() {
		switch {
		case e.Action == "grouplife.policy_expired" && e.EntityID == lapsed.ID:
			foundExpiry = true
		case e.Action == "employer.compliance_degraded" && e.EntityID == "emp-gl-lapsed":
			var after map[string]any
			if json.Unmarshal(e.After, &after) == nil &&
				after["from"] == "COMPLIANT" && after["to"] == "WATCH" &&
				after["reason"] == "group_life_expired" {
				foundDegrade = true
			}
		}
	}
	if !foundExpiry || !foundDegrade {
		t.Fatalf("audit mirrors missing: expiry=%v degrade=%v", foundExpiry, foundDegrade)
	}

	// Notifications dispatched through the templated service.
	if trail := d.notify.AuditTrail("t1"); len(trail) != 2 {
		t.Fatalf("notify trail = %d records, want 2", len(trail))
	}

	// Idempotent re-run: nothing re-transitions, renewal window re-derives.
	rr = doJob(t, h, "/api/v1/jobs/group-life-sweep", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.ExpiredCount != 0 {
		t.Fatalf("re-run must not re-transition: %+v", sum)
	}
}

// TestJobGroupLifeSweepStaffGated: job routes reject non-staff callers.
func TestJobGroupLifeSweepStaffGated(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	rr := doJob(t, h, "/api/v1/jobs/group-life-sweep", "")
	if rr.Code != http.StatusForbidden && rr.Code != http.StatusUnauthorized {
		t.Fatalf("ungated status = %d (%s)", rr.Code, strings.TrimSpace(rr.Body.String()))
	}
}

// TestJobGroupLifeSweepNilNotify: an unconfigured notify service is not
// fatal — the sweep still transitions and reports zero dispatches.
func TestJobGroupLifeSweepNilNotify(t *testing.T) {
	d := newTestDeps()
	d.notify = nil
	h := d.handler()
	eng := groupLifeEngine()
	now := time.Now().UTC()
	registerGLPolicy(t, eng, "t1", "emp-gl-nonotify", now.AddDate(0, 0, -2))

	rr := doJob(t, h, "/api/v1/jobs/group-life-sweep", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		ExpiredCount int `json:"expired_count"`
		Notified     int `json:"notified"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.ExpiredCount != 1 || sum.Notified != 0 {
		t.Fatalf("nil notify summary = %+v", sum)
	}
}

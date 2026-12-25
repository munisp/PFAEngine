package main

// Wave 13 Track G (C5) route test: POST /api/v1/agents/{id}/activity
// accepts the optional insurance-bundle attachment (bundle_code +
// bundle_premium_kobo) and reports the bundle mix on the assessment.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
)

func TestAgentsActivityBundleRoute(t *testing.T) {
	d := newAgentDeps()
	h := d.handler()
	ag := d.agents.Accredit("t1", "Awabah Field Agent", "0801", "LA", 250, time.Now())
	base := "/api/v1/agents/" + ag.ID

	// Bundled ENROLMENT: the Awabah partner product attaches to the row.
	rr := agentsReq(t, h, http.MethodPost, base+"/activity", "t1",
		`{"member_id":"m-1","kind":"ENROLMENT","ref":"b-1","bundle_code":"AWB-HEALTH","bundle_premium_kobo":150000}`, "STAFF")
	if rr.Code != http.StatusCreated {
		t.Fatalf("bundled enrolment status = %d (%s)", rr.Code, rr.Body.String())
	}
	var act agents.Activity
	if err := json.Unmarshal(rr.Body.Bytes(), &act); err != nil {
		t.Fatal(err)
	}
	if act.BundleCode != "AWB-HEALTH" || act.BundlePremiumKobo != 150000 {
		t.Fatalf("activity = %+v", act)
	}

	// Ref idempotency is preserved with the bundle attached.
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1",
		`{"member_id":"m-1","kind":"ENROLMENT","ref":"b-1","bundle_code":"AWB-HEALTH","bundle_premium_kobo":150000}`, "STAFF")
	var dup agents.Activity
	if err := json.Unmarshal(rr.Body.Bytes(), &dup); err != nil || dup.ID != act.ID {
		t.Fatalf("idempotent repeat = %+v, %v (want %s)", dup, err, act.ID)
	}

	// A premium without a product code is rejected (422).
	rr = agentsReq(t, h, http.MethodPost, base+"/activity", "t1",
		`{"member_id":"m-2","kind":"ENROLMENT","bundle_premium_kobo":100}`, "STAFF")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("premium-without-code status = %d, want 422", rr.Code)
	}

	// The assessment reports the bundle mix for the current quarter (the
	// activities above are recorded at time.Now()).
	now := time.Now().UTC()
	period := fmt.Sprintf("%d-Q%d", now.Year(), (int(now.Month())-1)/3+1)
	rr = agentsReq(t, h, http.MethodPost, base+"/assess", "t1",
		`{"period":"`+period+`","management_fees_kobo":100000}`, "STAFF")
	if rr.Code != http.StatusCreated {
		t.Fatalf("assess status = %d (%s)", rr.Code, rr.Body.String())
	}
	var asm agents.KPIAssessment
	if err := json.Unmarshal(rr.Body.Bytes(), &asm); err != nil {
		t.Fatal(err)
	}
	mix := asm.BundleMix["AWB-HEALTH"]
	if len(asm.BundleMix) != 1 || mix.Count != 1 || mix.PremiumKobo != 150000 {
		t.Fatalf("bundle_mix = %v", asm.BundleMix)
	}
}

package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

// TestKYCVerifiedAdvancesOnboarding proves the eKYC -> onboarding bridge
// end-to-end over HTTP: an open MEMBER case's identity-evidence steps are
// backfilled when the eKYC session for the case is verified (here via a
// staff override of the fail-closed manual-review decision), consent stays
// manual (NDPA), and the remaining manual steps complete to activation.
func TestKYCVerifiedAdvancesOnboarding(t *testing.T) {
	d := newTestDeps()
	bus := events.NewBus()
	d.ekyc.SetBus(bus)
	d.subscribeEvents(bus)
	h := d.handler()

	// Open the MEMBER onboarding case.
	rr := do(t, h, http.MethodPost, "/api/v1/onboarding", "t1",
		`{"stakeholder":"MEMBER","full_name":"KYC Bridge","dob":"1990-01-01","phone":"+2348000000066","email":"bridge@example.com","nin":"12345678901","bvn":"10987654321"}`)
	if rr.Code != 201 {
		t.Fatalf("create case = %d: %s", rr.Code, rr.Body.String())
	}
	var c struct {
		ID string `json:"id"`
	}
	mustJSON(t, rr, &c)

	// Run the eKYC session against the case (fail-closed sidecar: the
	// session routes to manual review, staff approve the override).
	rr = do(t, h, http.MethodPost, "/api/v1/ekyc/sessions", "t1", `{"member_id":"`+c.ID+`"}`)
	if rr.Code != 201 {
		t.Fatalf("ekyc start = %d: %s", rr.Code, rr.Body.String())
	}
	var s struct {
		ID string `json:"id"`
	}
	mustJSON(t, rr, &s)
	for _, step := range []struct{ path, body string }{
		{"/document", `{"kind":"nin_slip","ref":"ref://1","image_b64":"aW1hZ2U="}`},
		{"/identity", `{"nin":"12345678901","name":"KYC Bridge","dob":"1990-01-01","phone":"+2348000000066"}`},
		{"/biometric", `{"frames":["ZnJhbWU="]}`},
		{"/decide", `{}`},
	} {
		rr = do(t, h, http.MethodPost, "/api/v1/ekyc/sessions/"+s.ID+step.path, "t1", step.body)
		if rr.Code != 200 {
			t.Fatalf("ekyc %s = %d: %s", step.path, rr.Code, rr.Body.String())
		}
	}
	rr = doStaff(t, h, http.MethodPost, "/api/v1/ekyc/sessions/"+s.ID+"/override", "t1", "checker@pfa.test", `{"approve":true,"note":"docs confirmed"}`)
	if rr.Code != 200 {
		t.Fatalf("override = %d: %s", rr.Code, rr.Body.String())
	}

	// The case's identity-evidence steps are backfilled; consent is not.
	rr = do(t, h, http.MethodGet, "/api/v1/onboarding/"+c.ID, "t1", "")
	if rr.Code != 200 {
		t.Fatalf("get case = %d", rr.Code)
	}
	var got struct {
		Status string `json:"status"`
		Steps  []struct {
			Name string `json:"name"`
			Done bool   `json:"done"`
		} `json:"steps"`
	}
	mustJSON(t, rr, &got)
	done := map[string]bool{}
	for _, st := range got.Steps {
		done[st.Name] = st.Done
	}
	for _, step := range []string{"nin_verify", "bvn_validate", "liveness_enroll"} {
		if !done[step] {
			t.Fatalf("step %s not backfilled: %+v", step, got.Steps)
		}
	}
	if done["consent_record"] || done["rsa_open"] {
		t.Fatalf("consent/rsa_open must stay manual: %+v", got.Steps)
	}
	if got.Status != "KYC_PENDING" {
		t.Fatalf("status = %s, want KYC_PENDING", got.Status)
	}

	// The remaining manual steps complete to activation.
	rr = do(t, h, http.MethodPost, "/api/v1/onboarding/"+c.ID+"/steps/consent_record", "t1", `{"consent":true}`)
	if rr.Code != 200 {
		t.Fatalf("consent = %d: %s", rr.Code, rr.Body.String())
	}
	rr = do(t, h, http.MethodPost, "/api/v1/onboarding/"+c.ID+"/steps/rsa_open", "t1", `{}`)
	if rr.Code != 200 {
		t.Fatalf("rsa_open = %d: %s", rr.Code, rr.Body.String())
	}
	var fin struct {
		Status string `json:"status"`
		RefID  string `json:"ref_id"`
	}
	mustJSON(t, rr, &fin)
	if fin.Status != "ACTIVE" || fin.RefID == "" {
		t.Fatalf("final case: %+v, want ACTIVE with ref_id", fin)
	}
	// The activated member exists.
	rr = do(t, h, http.MethodGet, "/api/v1/members/"+fin.RefID+"/balance", "t1", "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"balance_kobo":0`) {
		t.Fatalf("balance = %d: %s", rr.Code, rr.Body.String())
	}
}

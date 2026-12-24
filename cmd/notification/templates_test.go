package main

// Registry tests (Wave 7): every template the Wave-6 workflow activities
// call (internal/workflow/activities.go) must be registered, must render
// with exactly the vars those activities send, and bad input must yield a
// 4xx response — never a panic.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// newRegistryDeps returns test deps with the production template registry
// registered (same wiring as main()).
func newRegistryDeps(t *testing.T) *deps {
	t.Helper()
	d, _ := newTestDeps(t)
	registerTemplates(d.svc)
	return d
}

// sendReq posts a /v1/notifications/send body and returns status + record.
func sendReq(t *testing.T, h http.Handler, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/notifications/send", strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", "t1")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var out map[string]any
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode 200 body: %v (%s)", err, rr.Body.String())
		}
	}
	return rr.Code, out
}

// TestRegisteredTemplatesRenderWithActivityVars sends each activity-called
// template with the EXACT vars the Wave-6 activities send and asserts the
// rendered body has no unreplaced {{placeholder}} left.
func TestRegisteredTemplatesRenderWithActivityVars(t *testing.T) {
	d := newRegistryDeps(t)
	h := d.handler()

	cases := []struct {
		name     string
		template string
		to       string
		vars     string // exact JSON fragment the activity sends
		contains []string
	}{
		{
			name: "liveness-reminder (SendLivenessReminder)", template: "liveness-reminder",
			to: "2348030000000", vars: `{"rsa_id":"rsa-123"}`,
			contains: []string{"rsa-123", "liveness", "3 months"},
		},
		{
			name: "member-notification (NotifyMember)", template: "member-notification",
			to: "2348030000001", vars: `{"ref":"TRF-77"}`,
			contains: []string{"TRF-77"},
		},
		{
			name: "nok-notification (NotifyNOK)", template: "nok-notification",
			to: "2348030000002", vars: `{"nok_id":"nok-9","claim_id":"clm-42"}`,
			contains: []string{"nok-9", "clm-42", "suspended"},
		},
		{
			name: "sla-alarm transfer (RaiseSLAAlarm)", template: "sla-alarm",
			to: "ops", vars: `{"subject":"RTS SLA breach","transfer_id":"trf-1"}`,
			contains: []string{"RTS SLA breach", "trf-1"},
		},
		{
			name: "sla-alarm claim (EscalateClaim)", template: "sla-alarm",
			to: "ops", vars: `{"subject":"claim docs SLA breach","claim_id":"clm-1"}`,
			contains: []string{"claim docs SLA breach", "clm-1"},
		},
		{
			name: "sla-alarm fcy ref (RaiseFCYSLAAlarm)", template: "sla-alarm",
			to: "ops", vars: `{"subject":"FCY 48h return SLA breach","ref":"fcy-8"}`,
			contains: []string{"FCY 48h return SLA breach", "fcy-8"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out := sendReq(t, h, fmt.Sprintf(
				`{"template_id":%q,"to":%q,"vars":%s}`, tc.template, tc.to, tc.vars))
			if code != http.StatusOK {
				t.Fatalf("status=%d, want 200", code)
			}
			body, _ := out["body"].(string)
			for _, want := range tc.contains {
				if !strings.Contains(body, want) {
					t.Errorf("body %q missing %q", body, want)
				}
			}
			if strings.Contains(body, "{{") {
				t.Errorf("body %q has unreplaced placeholders", body)
			}
		})
	}
}

// TestLivenessReminderWhatsAppMapping verifies the Meta template-name
// mapping and positional params (rsa_id is the single positional variable
// ops must register with Meta as liveness_reminder, body {{1}}).
func TestLivenessReminderWhatsAppMapping(t *testing.T) {
	d := newRegistryDeps(t)
	var gotTemplate string
	var gotParams []string
	d.svc.SendWhatsApp = func(ctx context.Context, to, template string, params []string) error {
		gotTemplate, gotParams = template, params
		return nil
	}
	h := d.handler()

	code, out := sendReq(t, h,
		`{"template_id":"liveness-reminder","to":"2348030000000","vars":{"rsa_id":"rsa-555"}}`)
	if code != http.StatusOK {
		t.Fatalf("status=%d, want 200", code)
	}
	if gotTemplate != "liveness_reminder" {
		t.Errorf("Meta template name = %q, want liveness_reminder", gotTemplate)
	}
	if !reflect.DeepEqual(gotParams, []string{"rsa-555"}) {
		t.Errorf("positional params = %v, want [rsa-555]", gotParams)
	}
	if dlv, _ := out["delivery_id"].(string); dlv != "whatsapp:liveness_reminder" {
		t.Errorf("delivery_id = %q, want whatsapp:liveness_reminder", dlv)
	}
}

// TestSendParamMismatchIs4xx: bad input must be a clean 4xx, never a panic
// or 5xx.
func TestSendParamMismatchIs4xx(t *testing.T) {
	d := newRegistryDeps(t)
	h := d.handler()

	cases := []struct {
		name string
		body string
		want int
	}{
		{"unknown template", `{"template_id":"no-such-template","to":"x","vars":{}}`, http.StatusUnprocessableEntity},
		{"vars wrong type (array)", `{"template_id":"member-notification","to":"x","vars":["ref"]}`, http.StatusBadRequest},
		{"vars wrong type (string)", `{"template_id":"member-notification","to":"x","vars":"ref"}`, http.StatusBadRequest},
		{"malformed json", `{"template_id":`, http.StatusBadRequest},
		{"no tenant header", `{"template_id":"member-notification","to":"x","vars":{}}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/notifications/send", strings.NewReader(tc.body))
			if tc.name != "no tenant header" {
				req.Header.Set("X-Tenant-ID", "t1")
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req) // must not panic
			if rr.Code != tc.want {
				t.Fatalf("status=%d body=%s, want %d", rr.Code, rr.Body.String(), tc.want)
			}
			if rr.Code >= 500 {
				t.Fatalf("5xx on bad input: %d", rr.Code)
			}
		})
	}

	// Missing vars render with placeholders (no crash) but still deliver.
	code, _ := sendReq(t, h, `{"template_id":"sla-alarm","to":"ops","vars":{"subject":"x"}}`)
	if code != http.StatusOK {
		t.Fatalf("sla-alarm without id vars: status=%d, want 200", code)
	}
}

// TestNormalizeAlarmVars pins the transfer_id/claim_id → ref normalization.
func TestNormalizeAlarmVars(t *testing.T) {
	vars := map[string]string{"subject": "s", "transfer_id": "t-1"}
	normalizeAlarmVars("sla-alarm", vars)
	if vars["ref"] != "t-1" {
		t.Errorf("transfer_id not normalized: %v", vars)
	}

	vars = map[string]string{"subject": "s", "claim_id": "c-1"}
	normalizeAlarmVars("sla-alarm", vars)
	if vars["ref"] != "c-1" {
		t.Errorf("claim_id not normalized: %v", vars)
	}

	// Explicit ref wins; other templates untouched.
	vars = map[string]string{"subject": "s", "ref": "fcy-1", "transfer_id": "t-9"}
	normalizeAlarmVars("sla-alarm", vars)
	if vars["ref"] != "fcy-1" {
		t.Errorf("explicit ref overwritten: %v", vars)
	}
	vars = map[string]string{"transfer_id": "t-1"}
	normalizeAlarmVars("member-notification", vars)
	if _, ok := vars["ref"]; ok {
		t.Errorf("non-alarm template mutated: %v", vars)
	}
}

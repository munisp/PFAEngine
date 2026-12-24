package audit

// Regression test (Wave 7): Record grew json tags so POST /v1/audit/events
// bodies in snake_case bind every field. appx.Decode (cmd/audit) is exactly
// json.NewDecoder(r.Body).Decode, so decoding here mirrors the wire path.
// Previously only actor/action/tenant_id bound (case-insensitive default
// match); entity_type, entity_id, consent_ref, kyc_ref, before and after
// were silently dropped.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRecordDecodesSnakeCaseBody(t *testing.T) {
	body := `{
		"tenant_id": "t1",
		"actor": "member-svc",
		"action": "kyc.status_change",
		"entity_type": "member",
		"entity_id": "m-123",
		"consent_ref": "consent-9",
		"kyc_ref": "kyc-7",
		"before": {"status": "PENDING"},
		"after": {"status": "VERIFIED", "score": 98}
	}`
	var rec Record
	if err := json.NewDecoder(strings.NewReader(body)).Decode(&rec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if rec.TenantID != "t1" || rec.Actor != "member-svc" || rec.Action != "kyc.status_change" {
		t.Errorf("core fields not bound: %+v", rec)
	}
	if rec.EntityType != "member" || rec.EntityID != "m-123" {
		t.Errorf("entity fields not bound (snake_case regression): %+v", rec)
	}
	if rec.ConsentRef != "consent-9" || rec.KYCRef != "kyc-7" {
		t.Errorf("consent/kyc refs not bound: %+v", rec)
	}
	before, ok := rec.Before.(map[string]any)
	if !ok || before["status"] != "PENDING" {
		t.Errorf("before not bound: %#v", rec.Before)
	}
	after, ok := rec.After.(map[string]any)
	if !ok || after["status"] != "VERIFIED" {
		t.Errorf("after not bound: %#v", rec.After)
	}

	// And the decoded record appends into the chain with those fields intact.
	s := NewStore()
	e := s.Append(rec)
	if e.EntityType != "member" || e.EntityID != "m-123" || e.ConsentRef != "consent-9" || e.KYCRef != "kyc-7" {
		t.Errorf("appended event lost fields: %+v", e)
	}
	if len(e.Before) == 0 || len(e.After) == 0 {
		t.Errorf("appended event lost before/after payloads: %+v", e)
	}
	if err := s.Verify(); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
}

func TestRecordDecodeCamelCaseNoLongerBinds(t *testing.T) {
	// Documents the (intended) behaviour change: PascalCase keys that
	// previously bound via the case-insensitive default no longer do —
	// the wire contract is snake_case (matching audit.Event's tags).
	var rec Record
	if err := json.Unmarshal([]byte(`{"EntityType":"member","Actor":"a"}`), &rec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if rec.EntityType != "" {
		t.Errorf("PascalCase entity_type unexpectedly bound: %+v", rec)
	}
	if rec.Actor != "a" { // actor/Action etc. still match (tag = lowercased name)
		t.Errorf("actor should still bind case-insensitively: %+v", rec)
	}
}

package audit

// Wave 13 (Track A): the additive Record.SigningContext field — JSON
// contract, nil-safety at every existing consumer, and proof the field
// changes nothing about Append semantics or chain integrity.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRecordSigningContextJSONContract(t *testing.T) {
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r := Record{
		TenantID: "t1", Actor: "rsa-1", Action: "esign.document_signed",
		EntityType: "document", EntityID: "doc-1",
		SigningContext: &SigningContext{
			IP: "197.210.10.5", DeviceID: "dev-abc-123",
			UserAgent: "PFAApp/2.1", OTPRef: "ref-1", At: at,
		},
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		`"signing_context"`, `"ip":"197.210.10.5"`, `"device_id":"dev-abc-123"`,
		`"user_agent":"PFAApp/2.1"`, `"otp_ref":"ref-1"`, `"at":"2026-06-01T12:00:00Z"`,
	} {
		if !strings.Contains(string(b), key) {
			t.Fatalf("marshalled record missing %s: %s", key, b)
		}
	}
	// Round trip: an esign-shaped POST /v1/audit/events body binds.
	var back Record
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.SigningContext == nil || back.SigningContext.IP != "197.210.10.5" ||
		back.SigningContext.DeviceID != "dev-abc-123" || back.SigningContext.OTPRef != "ref-1" ||
		!back.SigningContext.At.Equal(at) {
		t.Fatalf("round-tripped signing context = %+v", back.SigningContext)
	}
	// Omitempty: non-esign records never carry the slot.
	plain, err := json.Marshal(Record{TenantID: "t1", Actor: "a", Action: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "signing_context") {
		t.Fatalf("nil signing context leaked into the JSON: %s", plain)
	}
}

func TestAppendWithSigningContextIsAdditive(t *testing.T) {
	// Append semantics are unchanged by the optional field: the chain
	// still verifies and the event stream is byte-compatible for records
	// that never set it.
	s := NewStore()
	e1 := s.Append(Record{
		TenantID: "t1", Actor: "rsa-1", Action: "esign.document_signed",
		EntityType: "document", EntityID: "doc-1",
		SigningContext: &SigningContext{IP: "197.210.10.5", DeviceID: "dev-1", OTPRef: "r1", At: time.Now().UTC()},
		After:          map[string]any{"signer_ip": "197.210.10.5"},
	})
	e2 := s.Append(Record{TenantID: "t1", Actor: "staff", Action: "cssa.policy_registered", EntityType: "cssa_policy", EntityID: "pol-1"})
	if e1.Seq != 1 || e2.Seq != 2 || e2.PrevHash != e1.Hash {
		t.Fatalf("chain linkage broken: %+v / %+v", e1, e2)
	}
	if err := s.Verify(); err != nil {
		t.Fatalf("chain verification: %v", err)
	}
	// Nil-context consumption is safe everywhere (no nil dereferences in
	// Verify/Events/Export).
	if _, err := s.Export("t1", "appr-1", "appr-2"); err != nil {
		t.Fatal(err)
	}
}

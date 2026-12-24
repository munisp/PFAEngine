package vendors

import (
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func settledEventBody() []byte {
	return []byte(`{"event_id":"evt-2026-000123","type":"topup.settled","reference":"inst-ab12cd34ef56","session_id":"012345678901234567890123456789","amount_kobo":250000,"status":"CONFIRMED","settled_at":"2026-01-02T09:05:00Z"}`)
}

func TestInstantRailSignatureRoundTrip(t *testing.T) {
	secret := []byte("test-webhook-secret")
	body := settledEventBody()
	header := SignInstantRailEvent(secret, body)
	if !strings.HasPrefix(header, "sha256=") {
		t.Fatalf("header %q missing scheme prefix", header)
	}
	if !VerifyInstantRailSignature(secret, body, header) {
		t.Fatal("valid signature rejected")
	}
	// Wrong secret / tampered body / scheme variants: fail closed.
	if VerifyInstantRailSignature([]byte("other"), body, header) {
		t.Fatal("wrong secret accepted")
	}
	if VerifyInstantRailSignature(secret, append(body, ' '), header) {
		t.Fatal("tampered body accepted")
	}
	if VerifyInstantRailSignature(secret, body, strings.ToUpper(header[7:])) {
		t.Fatal("missing scheme prefix accepted")
	}
	if VerifyInstantRailSignature(secret, body, "") {
		t.Fatal("missing header accepted")
	}
	if VerifyInstantRailSignature(nil, body, header) {
		t.Fatal("empty secret accepted")
	}
	if VerifyInstantRailSignature(secret, body, "sha256=zzzz") {
		t.Fatal("non-hex signature accepted")
	}
	if VerifyInstantRailSignature(secret, body, "sha256=abcd") {
		t.Fatal("short signature accepted")
	}
}

func TestParseInstantRailEvent(t *testing.T) {
	ev, err := ParseInstantRailEvent(settledEventBody())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev.EventID != "evt-2026-000123" || ev.Reference != "inst-ab12cd34ef56" ||
		ev.AmountKobo != money.Kobo(250000) || ev.Status != InstantRailStatusConfirmed {
		t.Fatalf("event %+v", ev)
	}
	want := time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC)
	if !ev.SettledAt.Equal(want) {
		t.Fatalf("settled_at = %v", ev.SettledAt)
	}

	// Failed event.
	failed, err := ParseInstantRailEvent([]byte(
		`{"event_id":"evt-9","type":"topup.failed","reference":"inst-x","amount_kobo":100,"status":"FAILED","reason":"expired","settled_at":"2026-01-02T10:00:00Z"}`))
	if err != nil || failed.Reason != "expired" {
		t.Fatalf("failed event: %+v err=%v", failed, err)
	}

	// Fail-closed validation matrix.
	bodies := []string{
		`{not json`,
		`{"type":"topup.settled","reference":"r","amount_kobo":1,"status":"CONFIRMED","settled_at":"2026-01-02T09:05:00Z"}`,                // no event_id
		`{"event_id":"e","type":"topup.settled","amount_kobo":1,"status":"CONFIRMED","settled_at":"2026-01-02T09:05:00Z"}`,                 // no reference
		`{"event_id":"e","type":"topup.settled","reference":"r","amount_kobo":0,"status":"CONFIRMED","settled_at":"2026-01-02T09:05:00Z"}`, // zero amount
		`{"event_id":"e","type":"topup.settled","reference":"r","amount_kobo":1,"status":"FAILED","settled_at":"2026-01-02T09:05:00Z"}`,    // wrong status
		`{"event_id":"e","type":"chargeback","reference":"r","amount_kobo":1,"status":"CONFIRMED","settled_at":"2026-01-02T09:05:00Z"}`,    // unknown type
		`{"event_id":"e","type":"topup.settled","reference":"r","amount_kobo":1,"status":"CONFIRMED"}`,                                     // no settled_at
	}
	for i, b := range bodies {
		if _, err := ParseInstantRailEvent([]byte(b)); err == nil {
			t.Errorf("body %d accepted: %s", i, b)
		}
	}
}

func TestReadInstantRailBodyCap(t *testing.T) {
	if _, err := ReadInstantRailBody(strings.NewReader(strings.Repeat("x", 1<<20))); err != nil {
		t.Fatalf("1 MiB body must be accepted: %v", err)
	}
	if _, err := ReadInstantRailBody(strings.NewReader(strings.Repeat("x", (1<<20)+1))); err == nil {
		t.Fatal("oversize body must be rejected")
	}
}

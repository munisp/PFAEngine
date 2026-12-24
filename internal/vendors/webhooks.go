package vendors

// webhooks.go — Wave 10 (Track C): signed settlement callbacks for the G9
// instant top-up rails.
//
// Wave 9 shipped confirmation webhook-free (PENDING rides the recon flow
// via the rail reference / NIP session id). This file adds the rail-side
// confirmation path: the collection rail (or the PFA's payment
// aggregator) calls back over HTTPS with an HMAC-SHA256 signature over
// the exact raw request body, keyed by the shared
// INSTANT_RAIL_WEBHOOK_SECRET.
//
// Signature scheme (fail-closed — an unsigned or mis-signed callback is
// rejected, never trusted):
//
//	X-InstantRail-Signature: sha256=<lowercase hex HMAC-SHA256(body)>
//
// Replay safety: event_id is the idempotency anchor; the store applying
// events (internal/contribution InstantStore.Settle) records applied ids
// and treats a replay as a no-op.

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// InstantRailSignatureHeader carries the HMAC signature on settlement
// callbacks (see the file comment for the scheme).
const InstantRailSignatureHeader = "X-InstantRail-Signature"

// instantRailSignaturePrefix is the required scheme prefix of the
// signature header value.
const instantRailSignaturePrefix = "sha256="

// Instant rail event types.
const (
	InstantRailEventSettled = "topup.settled"
	InstantRailEventFailed  = "topup.failed"
)

// Instant rail settlement statuses carried by events.
const (
	InstantRailStatusConfirmed = "CONFIRMED"
	InstantRailStatusFailed    = "FAILED"
)

// InstantRailEvent is one signed settlement callback payload:
//
//	{"event_id":"evt-2026-000123","type":"topup.settled",
//	 "reference":"inst-ab12cd34ef56","session_id":"0123...",
//	 "amount_kobo":250000,"status":"CONFIRMED","settled_at":"RFC3339"}
//
// reference is the deterministic rail reference issued at initiation (the
// recon anchor); session_id echoes the NIP tracking token when present.
type InstantRailEvent struct {
	EventID    string     `json:"event_id"`
	Type       string     `json:"type"`
	Reference  string     `json:"reference"`
	SessionID  string     `json:"session_id,omitempty"`
	AmountKobo money.Kobo `json:"amount_kobo"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason,omitempty"`
	SettledAt  time.Time  `json:"settled_at"`
}

// Validate enforces the mandatory fields of the callback contract
// (fail-closed: a malformed event is rejected, never applied).
func (e InstantRailEvent) Validate() error {
	if strings.TrimSpace(e.EventID) == "" {
		return errors.New("vendors: instant rail event: event_id is required")
	}
	if strings.TrimSpace(e.Reference) == "" {
		return errors.New("vendors: instant rail event: reference is required")
	}
	if e.AmountKobo <= 0 {
		return errors.New("vendors: instant rail event: amount_kobo must be a positive integer")
	}
	switch e.Type {
	case InstantRailEventSettled:
		if e.Status != InstantRailStatusConfirmed {
			return fmt.Errorf("vendors: instant rail event: %s must carry status CONFIRMED", e.Type)
		}
	case InstantRailEventFailed:
		if e.Status != InstantRailStatusFailed {
			return fmt.Errorf("vendors: instant rail event: %s must carry status FAILED", e.Type)
		}
	default:
		return fmt.Errorf("vendors: instant rail event: unknown type %q", e.Type)
	}
	if e.SettledAt.IsZero() {
		return errors.New("vendors: instant rail event: settled_at is required")
	}
	return nil
}

// SignInstantRailEvent computes the signature header value for a raw
// request body: "sha256=" + lowercase hex HMAC-SHA256 with the shared
// webhook secret. Rails sign the exact bytes they send; receivers verify
// the exact bytes they read (no re-serialisation on either side).
func SignInstantRailEvent(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return instantRailSignaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// VerifyInstantRailSignature checks a callback's signature header against
// the raw body in constant time. Fail-closed: an empty secret, a missing
// header, the wrong scheme prefix, or any mismatch is false.
func VerifyInstantRailSignature(secret, body []byte, header string) bool {
	if len(secret) == 0 {
		return false
	}
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, instantRailSignaturePrefix) {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(header, instantRailSignaturePrefix))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return subtle.ConstantTimeCompare(got, mac.Sum(nil)) == 1
}

// ParseInstantRailEvent decodes and validates one callback payload
// (fail-closed on malformed JSON or invalid fields).
func ParseInstantRailEvent(body []byte) (InstantRailEvent, error) {
	var ev InstantRailEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return InstantRailEvent{}, fmt.Errorf("vendors: instant rail event: malformed payload: %w", err)
	}
	if err := ev.Validate(); err != nil {
		return InstantRailEvent{}, err
	}
	return ev, nil
}

// ReadInstantRailBody reads a callback body with a hard 1 MiB cap —
// settlement events are small JSON documents; anything larger is an
// error, not a truncation.
func ReadInstantRailBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > 1<<20 {
		return nil, errors.New("vendors: instant rail callback body too large")
	}
	return body, nil
}

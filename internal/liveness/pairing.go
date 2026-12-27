package liveness

// Wave 20 (Track B): challenge-response liveness PAIRING for
// high-assurance flows. A plain liveness verdict proves "a live human was
// present for challenge C" — it says nothing about WHICH business action
// that proof unlocks, so a passed challenge could be replayed against a
// different high-assurance action (withdrawal over a threshold, e-sign
// ceremony, ...). Pairing closes that gap:
//
//   - A challenge issued FOR an action (IssueForAction) carries a binding
//     hash H = sha256(tenant|session|action_type|action_ref|nonce|expiry)
//     over the exact action tuple the proof is meant to unlock.
//   - On a PASSED verdict the Pairing issues a short-lived, single-use
//     pairing ticket: an HMAC-SHA256 (key from LIVENESS_PAIRING_KEY) over
//     {ticket_id, binding_hash, expiry}. The ticket is bearer-proof that
//     THIS action's liveness ceremony completed, and nothing else.
//   - VerifyTicket(action_type, action_ref, ticket) enforces, fail-closed
//     and in constant time: well-formed, issued-here, HMAC intact, not
//     expired, not replayed, and bound to the SAME action tuple.
//
// Fail-closed invariants:
//   - LIVENESS_PAIRING_KEY unset: issuing a ticket is an error
//     (ErrPairingKeyUnset) and verifying one is an error — enforcement
//     call-sites must treat both as deny, never as pass.
//   - Tickets are single-use: a successful verify consumes the ticket; a
//     second verify (replay) is ErrTicketUsed.
//   - Tickets never carry and are never logged with PII or biometric
//     material — they reference only the binding hash.
//   - Stdlib only (crypto/hmac, crypto/sha256, crypto/subtle, crypto/rand).

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultTicketTTL bounds how long a pairing ticket stays usable.
	DefaultTicketTTL = 120 * time.Second
	// DefaultRequiredAboveKobo is the default amount threshold (integer
	// kobo) at or above which high-assurance money movement requires a
	// pairing ticket: ₦1,000,000 = 100,000,000 kobo.
	DefaultRequiredAboveKobo int64 = 100000000
	// ticketIDBytes is the raw entropy behind the hex ticket id.
	ticketIDBytes = 12
	// ticketPrefix versions the wire format.
	ticketPrefix = "plt1"
)

// Canonical action types a pairing ticket can be bound to. Call-sites use
// these so issue and verify always agree on the tuple.
const (
	// ActionTypeWithdrawal binds a ticket to one money-out action; the
	// action_ref identifies the account (e.g. "micropension:{memberID}").
	ActionTypeWithdrawal = "withdrawal"
	// ActionTypeESign binds a ticket to one e-sign ceremony; the action_ref
	// is the esign session id.
	ActionTypeESign = "esign"
	// ActionTypeNomineeUpdate binds a ticket to one nominee/succession
	// change (create, update or delete of a member's nominations); the
	// action_ref is the member/RSA id. Nominee changes are ALWAYS paired
	// regardless of amount: they redirect every future death-benefit
	// payout, an identity-level change with no kobo threshold.
	ActionTypeNomineeUpdate = "nominee.update"
	// ActionTypeClaimInstructPayment binds a ticket to one benefit-claim
	// payment instruction (MoveMoney); the action_ref is the claim id.
	ActionTypeClaimInstructPayment = "claim.instruct_payment"
	// ActionTypeClaimConfirmPaid binds a ticket to one benefit-claim paid
	// confirmation (settlement of the payout clearing account, MoveMoney);
	// the action_ref is the claim id.
	ActionTypeClaimConfirmPaid = "claim.confirm_paid"
	// ActionTypeTransferApprove binds a ticket to one PFA-to-PFA transfer
	// staff-approval step (submission into the RTS quarterly cycle); the
	// action_ref is the transfer id.
	ActionTypeTransferApprove = "transfer.approve"
	// ActionTypeTransferSettle binds a ticket to one PFA-to-PFA transfer
	// settlement (value moves between PFAs); the action_ref is the
	// transfer id.
	ActionTypeTransferSettle = "transfer.settle"
)

var (
	// ErrPairingKeyUnset is fail-closed: enforcement is on but the HMAC
	// key (LIVENESS_PAIRING_KEY) is not configured.
	ErrPairingKeyUnset = errors.New("liveness: pairing key not configured (set LIVENESS_PAIRING_KEY)")
	// ErrPairingNotBound rejects ticket issuance for a challenge that was
	// not issued for an action (no binding hash).
	ErrPairingNotBound = errors.New("liveness: challenge is not action-bound")
	// ErrPairingNotPassed rejects ticket issuance for a non-PASSED verdict.
	ErrPairingNotPassed = errors.New("liveness: pairing tickets require a PASSED verdict")

	ErrTicketMalformed   = errors.New("liveness: pairing ticket malformed")
	ErrTicketSignature   = errors.New("liveness: pairing ticket signature mismatch")
	ErrTicketUnknown     = errors.New("liveness: pairing ticket not issued by this engine")
	ErrTicketExpired     = errors.New("liveness: pairing ticket expired")
	ErrTicketUsed        = errors.New("liveness: pairing ticket already used")
	ErrTicketWrongAction = errors.New("liveness: pairing ticket bound to a different action")
)

// BindingHash derives the action-binding hash carried by a paired
// challenge: sha256(tenant|session|action_type|action_ref|nonce|expiry).
// The expiry is canonicalised to UTC RFC3339Nano so the hash is stable
// across timezones.
func BindingHash(tenant, sessionID, actionType, actionRef, nonce string, expiry time.Time) string {
	h := sha256.New()
	h.Write([]byte(strings.Join([]string{
		tenant, sessionID, actionType, actionRef, nonce,
		expiry.UTC().Format(time.RFC3339Nano),
	}, "|")))
	return hex.EncodeToString(h.Sum(nil))
}

// PairingKeyFromEnv returns the raw bytes of LIVENESS_PAIRING_KEY, or nil
// when unset. Nil must be treated as fail-closed by every enforcement
// call-site (IssueTicket/VerifyTicket both refuse a nil key).
func PairingKeyFromEnv() []byte {
	if k := strings.TrimSpace(os.Getenv("LIVENESS_PAIRING_KEY")); k != "" {
		return []byte(k)
	}
	return nil
}

// TicketTTLFromEnv parses LIVENESS_TICKET_TTL (seconds); unset or invalid
// values yield DefaultTicketTTL (120s).
func TicketTTLFromEnv() time.Duration {
	if v := strings.TrimSpace(os.Getenv("LIVENESS_TICKET_TTL")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return DefaultTicketTTL
}

// RequiredAboveKoboFromEnv parses LIVENESS_REQUIRED_ABOVE_KOBO (integer
// kobo); unset or invalid values yield DefaultRequiredAboveKobo (₦1m).
func RequiredAboveKoboFromEnv() int64 {
	if v := strings.TrimSpace(os.Getenv("LIVENESS_REQUIRED_ABOVE_KOBO")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultRequiredAboveKobo
}

// Pairing issues and verifies single-use action-pairing tickets. Safe for
// concurrent use; state is in-memory only (tickets contain no PII, and a
// restart simply invalidates in-flight tickets — clients re-run liveness).
type Pairing struct {
	mu   sync.Mutex
	key  []byte // HMAC key; nil/empty fails closed
	ttl  time.Duration
	now  func() time.Time
	rand io.Reader
	// issued maps ticket id -> metadata. The id itself is public (it is
	// inside the ticket); integrity comes from the keyed HMAC.
	issued map[string]pairingTicketMeta
}

type pairingTicketMeta struct {
	bindingHash string
	actionType  string
	actionRef   string
	expiresAt   time.Time
	used        bool
}

// NewPairing builds a pairing engine. A nil/empty key is allowed at
// construction (env may be unset) but every Issue/Verify then fails closed
// with ErrPairingKeyUnset. A ttl <= 0 falls back to DefaultTicketTTL.
func NewPairing(key []byte, ttl time.Duration) *Pairing {
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	return &Pairing{
		key:    key,
		ttl:    ttl,
		now:    func() time.Time { return time.Now().UTC() },
		rand:   rand.Reader,
		issued: map[string]pairingTicketMeta{},
	}
}

// SetClock overrides the clock (tests / expiry injection).
func (p *Pairing) SetClock(f func() time.Time) { p.mu.Lock(); p.now = f; p.mu.Unlock() }

// Configured reports whether a pairing key is set (without exposing it).
// When false every Issue/Verify fails closed — the verification-status
// surfaces report this state honestly instead of implying pairing works.
func (p *Pairing) Configured() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.key) > 0
}

// SetRand overrides the entropy source (tests). Must remain crypto/rand in
// production.
func (p *Pairing) SetRand(r io.Reader) { p.mu.Lock(); p.rand = r; p.mu.Unlock() }

// mac computes the keyed HMAC-SHA256 over the ticket's authenticated
// fields: ticket_id | binding_hash | expiry. The result hex-encodes into
// the ticket's trailing segment.
func (p *Pairing) mac(key []byte, ticketID, bindingHash string, expiry time.Time) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(strings.Join([]string{
		ticketPrefix, ticketID, bindingHash,
		expiry.UTC().Format(time.RFC3339Nano),
	}, "|")))
	return m.Sum(nil)
}

// IssueTicket mints a single-use pairing ticket for a PASSED verdict over
// an ACTION-BOUND challenge. It fails closed when the key is unset, the
// challenge carries no binding, or the verdict did not pass (or does not
// belong to the challenge).
func (p *Pairing) IssueTicket(c Challenge, v Verdict) (ticket string, expiresAt time.Time, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.key) == 0 {
		return "", time.Time{}, ErrPairingKeyUnset
	}
	if c.BindingHash == "" || c.ActionType == "" || c.ActionRef == "" {
		return "", time.Time{}, ErrPairingNotBound
	}
	if !v.Passed || v.ChallengeID != c.ID {
		return "", time.Time{}, ErrPairingNotPassed
	}
	idB := make([]byte, ticketIDBytes)
	if _, err := io.ReadFull(p.rand, idB); err != nil {
		return "", time.Time{}, fmt.Errorf("liveness: entropy failure: %w", err)
	}
	id := hex.EncodeToString(idB)
	// Truncate to whole seconds: the wire form carries Unix seconds, so the
	// stored expiry must round-trip byte-for-byte.
	expiry := p.now().Add(p.ttl).UTC().Truncate(time.Second)
	sig := p.mac(p.key, id, c.BindingHash, expiry)
	p.sweepLocked(p.now())
	p.issued[id] = pairingTicketMeta{
		bindingHash: c.BindingHash,
		actionType:  c.ActionType,
		actionRef:   c.ActionRef,
		expiresAt:   expiry,
	}
	return strings.Join([]string{ticketPrefix, id, strconv.FormatInt(expiry.Unix(), 10), hex.EncodeToString(sig)}, "."), expiry, nil
}

// splitTicket parses the wire form "plt1.<id>.<expiryUnix>.<macHex>".
func splitTicket(ticket string) (id, macHex string, expiry time.Time, err error) {
	parts := strings.Split(ticket, ".")
	if len(parts) != 4 || parts[0] != ticketPrefix {
		return "", "", time.Time{}, ErrTicketMalformed
	}
	sec, perr := strconv.ParseInt(parts[2], 10, 64)
	if perr != nil {
		return "", "", time.Time{}, ErrTicketMalformed
	}
	return parts[1], parts[3], time.Unix(sec, 0).UTC(), nil
}

// VerifyTicket checks a pairing ticket for the given action tuple,
// fail-closed and in constant time: well-formed, issued here, HMAC intact,
// not expired, not already used, and bound to the SAME action_type +
// action_ref. A SUCCESSFUL verify consumes the ticket (single-use — a
// replay returns ErrTicketUsed); failed verifies never consume it, so a
// wrong-action probe cannot burn a legitimate ticket.
func (p *Pairing) VerifyTicket(actionType, actionRef, ticket string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.key) == 0 {
		return ErrPairingKeyUnset
	}
	id, macHex, expiry, err := splitTicket(ticket)
	if err != nil {
		return err
	}
	meta, ok := p.issued[id]
	if !ok {
		return ErrTicketUnknown
	}
	got, decErr := hex.DecodeString(macHex)
	if decErr != nil || subtle.ConstantTimeCompare(got, p.mac(p.key, id, meta.bindingHash, meta.expiresAt)) != 1 {
		return ErrTicketSignature
	}
	// The wire expiry must match the issued expiry — both are HMAC'd, but
	// compare before trusting the parsed value.
	if !expiry.Equal(meta.expiresAt) {
		return ErrTicketSignature
	}
	if meta.used {
		return ErrTicketUsed
	}
	if !p.now().Before(meta.expiresAt) {
		return ErrTicketExpired
	}
	if subtle.ConstantTimeCompare([]byte(meta.actionType), []byte(actionType)) != 1 ||
		subtle.ConstantTimeCompare([]byte(meta.actionRef), []byte(actionRef)) != 1 {
		return ErrTicketWrongAction
	}
	meta.used = true
	p.issued[id] = meta
	return nil
}

// sweepLocked drops expired-and-used tickets so the map stays bounded.
// Unexpired tickets (even used ones) are retained so replay can be told
// apart from never-issued until they age out. Callers hold p.mu.
func (p *Pairing) sweepLocked(now time.Time) {
	for id, m := range p.issued {
		if m.used && now.After(m.expiresAt) {
			delete(p.issued, id)
		}
	}
}

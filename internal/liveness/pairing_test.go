package liveness

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// issuePaired issues an action-bound challenge and completes it with a
// passing response, returning the engine, challenge and verdict.
func issuePaired(t *testing.T, e *Engine, actionRef string) (Challenge, Verdict) {
	t.Helper()
	c, err := e.IssueForAction("t1", "sess-1", "withdrawal", actionRef)
	if err != nil {
		t.Fatal(err)
	}
	if c.BindingHash == "" || c.ActionType != "withdrawal" || c.ActionRef != actionRef {
		t.Fatalf("challenge must carry the binding: %+v", c)
	}
	want := BindingHash("t1", "sess-1", "withdrawal", actionRef, c.Nonce, c.ExpiresAt)
	if c.BindingHash != want {
		t.Fatalf("binding hash mismatch: got %s want %s", c.BindingHash, want)
	}
	v, err := e.Respond(c.ID, c.Nonce, passResults(c.Actions, 0.9))
	if err != nil || !v.Passed {
		t.Fatalf("verdict should pass: %+v err=%v", v, err)
	}
	return c, v
}

func TestPairingTicketHappyPath(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	c, v := issuePaired(t, e, "micropension:rsa-1")
	ticket, expiry, err := p.IssueTicket(c, v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ticket, "plt1.") || len(strings.Split(ticket, ".")) != 4 {
		t.Fatalf("bad ticket wire form: %q", ticket)
	}
	if ttl := time.Until(expiry); ttl <= 0 || ttl > DefaultTicketTTL {
		t.Fatalf("ticket TTL = %v, want within %v", ttl, DefaultTicketTTL)
	}
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", ticket); err != nil {
		t.Fatalf("valid ticket must verify: %v", err)
	}
}

func TestPairingReplayConsumedOnce(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	c, v := issuePaired(t, e, "micropension:rsa-1")
	ticket, _, err := p.IssueTicket(c, v)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", ticket); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", ticket); !errors.Is(err, ErrTicketUsed) {
		t.Fatalf("replay must fail with ErrTicketUsed, got %v", err)
	}
}

func TestPairingTTLExpiry(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	now := time.Now()
	p.SetClock(func() time.Time { return now })
	c, v := issuePaired(t, e, "micropension:rsa-1")
	ticket, _, err := p.IssueTicket(c, v)
	if err != nil {
		t.Fatal(err)
	}
	p.SetClock(func() time.Time { return now.Add(DefaultTicketTTL + time.Second) })
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", ticket); !errors.Is(err, ErrTicketExpired) {
		t.Fatalf("expired ticket must fail with ErrTicketExpired, got %v", err)
	}
}

func TestPairingWrongActionRefRejected(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	c, v := issuePaired(t, e, "micropension:rsa-1")
	ticket, _, err := p.IssueTicket(c, v)
	if err != nil {
		t.Fatal(err)
	}
	// Same ticket, different action_ref -> rejected.
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-2", ticket); !errors.Is(err, ErrTicketWrongAction) {
		t.Fatalf("wrong action_ref must fail, got %v", err)
	}
	// Different action_type -> rejected.
	if err := p.VerifyTicket("esign", "micropension:rsa-1", ticket); !errors.Is(err, ErrTicketWrongAction) {
		t.Fatalf("wrong action_type must fail, got %v", err)
	}
	// A failed probe must NOT consume the legitimate ticket.
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", ticket); err != nil {
		t.Fatalf("wrong-action probe must not consume the ticket: %v", err)
	}
}

func TestPairingBindingMismatchRejected(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	// A ticket minted for one action cannot verify for another even when
	// both challenges passed.
	c1, v1 := issuePaired(t, e, "micropension:rsa-1")
	ticket, _, err := p.IssueTicket(c1, v1)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyTicket("withdrawal", "nominee:rsa-1", ticket); !errors.Is(err, ErrTicketWrongAction) {
		t.Fatalf("cross-action replay must fail, got %v", err)
	}
}

func TestPairingUnsetKeyFailsClosed(t *testing.T) {
	e := New(0.60)
	p := NewPairing(nil, 0) // LIVENESS_PAIRING_KEY unset, enforcement on
	c, v := issuePaired(t, e, "micropension:rsa-1")
	if _, _, err := p.IssueTicket(c, v); !errors.Is(err, ErrPairingKeyUnset) {
		t.Fatalf("issue with unset key must fail closed, got %v", err)
	}
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", "plt1.x.0.y"); !errors.Is(err, ErrPairingKeyUnset) {
		t.Fatalf("verify with unset key must fail closed, got %v", err)
	}
}

func TestPairingHMACTamperRejected(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	c, v := issuePaired(t, e, "micropension:rsa-1")
	ticket, _, err := p.IssueTicket(c, v)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(ticket, ".")
	// Tamper with the signature.
	parts[3] = strings.Repeat("0", len(parts[3]))
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", strings.Join(parts, ".")); !errors.Is(err, ErrTicketSignature) {
		t.Fatalf("tampered MAC must fail, got %v", err)
	}
	// Tamper with the expiry segment.
	parts = strings.Split(ticket, ".")
	parts[2] = "9999999999"
	if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", strings.Join(parts, ".")); !errors.Is(err, ErrTicketSignature) {
		t.Fatalf("tampered expiry must fail (MAC covers it), got %v", err)
	}
	// A ticket from a different key must not verify.
	p2 := NewPairing([]byte("other-key"), 0)
	if err := p2.VerifyTicket("withdrawal", "micropension:rsa-1", ticket); !errors.Is(err, ErrTicketUnknown) {
		t.Fatalf("foreign ticket must fail, got %v", err)
	}
	// Malformed tickets fail closed.
	for _, bad := range []string{"", "plt1", "plt1.a.b", "plt2.a.1.c", "plt1.a.notanumber.c"} {
		if err := p.VerifyTicket("withdrawal", "micropension:rsa-1", bad); !errors.Is(err, ErrTicketMalformed) {
			t.Fatalf("malformed ticket %q must fail with ErrTicketMalformed, got %v", bad, err)
		}
	}
}

func TestPairingIssueTicketGuards(t *testing.T) {
	e := New(0.60)
	p := NewPairing([]byte("test-key"), 0)
	// Unpaired challenge: no binding -> no ticket.
	c, _ := e.Issue("sess-plain")
	v, err := e.Respond(c.ID, c.Nonce, passResults(c.Actions, 0.9))
	if err != nil || !v.Passed {
		t.Fatal(err)
	}
	if _, _, err := p.IssueTicket(c, v); !errors.Is(err, ErrPairingNotBound) {
		t.Fatalf("unpaired challenge must not mint tickets, got %v", err)
	}
	// Failed verdict: no ticket.
	c2, _ := e.IssueForAction("t1", "sess-2", "withdrawal", "micropension:rsa-1")
	v2, err := e.Respond(c2.ID, c2.Nonce, passResults(c2.Actions, 0.1))
	if err != nil {
		t.Fatal(err)
	}
	if v2.Passed {
		t.Fatal("0.1 mean score must fail")
	}
	if _, _, err := p.IssueTicket(c2, v2); !errors.Is(err, ErrPairingNotPassed) {
		t.Fatalf("failed verdict must not mint a ticket, got %v", err)
	}
}

func TestPairingIssueForActionValidation(t *testing.T) {
	e := New(0)
	if _, err := e.IssueForAction("t1", "sess-1", "", "ref"); err == nil {
		t.Fatal("empty action_type must be rejected")
	}
	if _, err := e.IssueForAction("t1", "sess-1", "withdrawal", ""); err == nil {
		t.Fatal("empty action_ref must be rejected")
	}
	if _, err := e.IssueForAction("t1", "", "withdrawal", "ref"); !errors.Is(err, ErrEmptySession) {
		t.Fatalf("empty session must be rejected, got %v", err)
	}
}

func TestPairingEnvKnobs(t *testing.T) {
	t.Setenv("LIVENESS_PAIRING_KEY", "")
	if PairingKeyFromEnv() != nil {
		t.Fatal("unset key must yield nil (fail-closed)")
	}
	t.Setenv("LIVENESS_PAIRING_KEY", "sekrit")
	if string(PairingKeyFromEnv()) != "sekrit" {
		t.Fatal("key env not honored")
	}
	t.Setenv("LIVENESS_TICKET_TTL", "")
	if got := TicketTTLFromEnv(); got != DefaultTicketTTL {
		t.Fatalf("unset TTL must default, got %v", got)
	}
	t.Setenv("LIVENESS_TICKET_TTL", "45")
	if got := TicketTTLFromEnv(); got != 45*time.Second {
		t.Fatalf("TTL env not honored, got %v", got)
	}
	t.Setenv("LIVENESS_TICKET_TTL", "banana")
	if got := TicketTTLFromEnv(); got != DefaultTicketTTL {
		t.Fatalf("invalid TTL must default, got %v", got)
	}
	t.Setenv("LIVENESS_REQUIRED_ABOVE_KOBO", "")
	if got := RequiredAboveKoboFromEnv(); got != DefaultRequiredAboveKobo {
		t.Fatalf("unset threshold must default to ₦1m, got %d", got)
	}
	if DefaultRequiredAboveKobo != 100000000 {
		t.Fatalf("default threshold must be ₦1,000,000 in kobo, got %d", DefaultRequiredAboveKobo)
	}
	t.Setenv("LIVENESS_REQUIRED_ABOVE_KOBO", "5000000")
	if got := RequiredAboveKoboFromEnv(); got != 5000000 {
		t.Fatalf("threshold env not honored, got %d", got)
	}
	t.Setenv("LIVENESS_REQUIRED_ABOVE_KOBO", "-5")
	if got := RequiredAboveKoboFromEnv(); got != DefaultRequiredAboveKobo {
		t.Fatalf("negative threshold must default, got %d", got)
	}
}

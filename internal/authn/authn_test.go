package authn

import (
	"errors"
	"testing"
	"time"
)

func TestLoginWithTOTP(t *testing.T) {
	s := NewService("0123456789abcdef-signing")
	a, err := s.CreateAccount("t1", "admin@pfa.ng", "s3cret", RoleTenantAdmin)
	if err != nil {
		t.Fatal(err)
	}
	// Without MFA enrollment: plain login.
	tok, err := s.Login("admin@pfa.ng", "s3cret", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tid, roles, err := s.VerifyToken(tok)
	if err != nil || tid != "t1" {
		t.Fatalf("token verify failed: %v %s", err, tid)
	}
	if err := RequireRole(roles, RoleOps); err != nil { // tenant admin passes all
		t.Fatal("tenant admin should pass RBAC")
	}
	// Enroll MFA.
	secret, err := s.EnrollMFA(a.Email)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	code, err := TOTP(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login("admin@pfa.ng", "s3cret", "", now); err != ErrMFARequired {
		t.Fatal("MFA must be required after enrollment")
	}
	if _, err := s.Login("admin@pfa.ng", "s3cret", "000000", now); err != ErrBadMFA {
		t.Fatalf("bad code: %v", err)
	}
	if _, err := s.Login("admin@pfa.ng", "s3cret", code, now); err != nil {
		t.Fatalf("valid TOTP rejected: %v", err)
	}
}

func TestTamperedTokenRejected(t *testing.T) {
	s := NewService("0123456789abcdef-signing")
	s.CreateAccount("t1", "ops@pfa.ng", "pw", RoleOps)
	tok, _ := s.Login("ops@pfa.ng", "pw", "", time.Now())
	if _, _, err := s.VerifyToken(tok + "x"); err != ErrBadToken {
		t.Fatal("tampered token must fail")
	}
}

// TestLoginEmbedsRSAIDs (Wave 6): when a resolver is attached, login
// resolves the account→RSA linkage and embeds the deduplicated RSA IDs in
// the signed token claims; they survive the verify round-trip.
func TestLoginEmbedsRSAIDs(t *testing.T) {
	s := NewService("0123456789abcdef-signing")
	s.SetRSAResolver(RSAResolverFunc(func(tenantID, email string) ([]string, error) {
		if tenantID != "t1" || email != "member@pfa.ng" {
			t.Errorf("resolver args = %q %q, want t1 member@pfa.ng", tenantID, email)
		}
		return []string{"rsa-2", "rsa-1", "rsa-2", ""}, nil
	}))
	if _, err := s.CreateAccount("t1", "member@pfa.ng", "s3cret", RoleMember); err != nil {
		t.Fatal(err)
	}
	tok, err := s.Login("member@pfa.ng", "s3cret", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cl, err := s.VerifyClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.RSAIDs) != 2 || cl.RSAIDs[0] != "rsa-2" || cl.RSAIDs[1] != "rsa-1" {
		t.Fatalf("rsa_ids = %v, want [rsa-2 rsa-1] (deduped, first-seen order)", cl.RSAIDs)
	}
	if !cl.OwnsRSA("rsa-1") || !cl.OwnsRSA("rsa-2") || cl.OwnsRSA("rsa-3") {
		t.Fatalf("OwnsRSA mismatch: %+v", cl)
	}
}

// TestLoginWithoutResolverCarriesNoRSAIDs: with no resolver attached the
// token has no self-service scope at all (staff accounts, in-memory dev).
func TestLoginWithoutResolverCarriesNoRSAIDs(t *testing.T) {
	s := NewService("0123456789abcdef-signing")
	if _, err := s.CreateAccount("t1", "ops@pfa.ng", "pw", RoleOps); err != nil {
		t.Fatal(err)
	}
	tok, err := s.Login("ops@pfa.ng", "pw", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cl, err := s.VerifyClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.RSAIDs) != 0 {
		t.Fatalf("rsa_ids = %v, want empty without resolver", cl.RSAIDs)
	}
	if cl.OwnsRSA("rsa-1") {
		t.Fatal("OwnsRSA must fail closed without a resolved mapping")
	}
}

// TestLoginResolverFailsClosed: a resolver error must NOT fail the login
// and must yield NO rsa_ids — a member with a broken linkage simply
// cannot self-serve (access is never widened on failure).
func TestLoginResolverFailsClosed(t *testing.T) {
	s := NewService("0123456789abcdef-signing")
	s.SetRSAResolver(RSAResolverFunc(func(string, string) ([]string, error) {
		return nil, errors.New("db down")
	}))
	if _, err := s.CreateAccount("t1", "member@pfa.ng", "s3cret", RoleMember); err != nil {
		t.Fatal(err)
	}
	tok, err := s.Login("member@pfa.ng", "s3cret", "", time.Now())
	if err != nil {
		t.Fatalf("resolver failure must not break login: %v", err)
	}
	cl, err := s.VerifyClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.RSAIDs) != 0 {
		t.Fatalf("rsa_ids = %v, want empty on resolver failure", cl.RSAIDs)
	}
}

// TestOwnsRSALegacySubject: the legacy dev-bridge / RSA-PIN-subject
// convention (subject or actor IS the RSA ID) still authorizes, and
// empty/nil claims fail closed.
func TestOwnsRSALegacySubject(t *testing.T) {
	legacy := &Claims{Subject: "rsa-1", Actor: "rsa-1"}
	if !legacy.OwnsRSA("rsa-1") {
		t.Fatal("legacy subject==rsa_id must still authorize (dev bridge)")
	}
	if legacy.OwnsRSA("rsa-2") {
		t.Fatal("legacy subject must not match other RSAs")
	}
	var nilClaims *Claims
	if nilClaims.OwnsRSA("rsa-1") {
		t.Fatal("nil claims must fail closed")
	}
	if legacy.OwnsRSA("") {
		t.Fatal("empty rsa id must never match")
	}
}

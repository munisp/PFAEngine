package svctoken

import (
	"testing"

	"github.com/munisp/pfaengine/internal/authn"
)

// A minted service token must verify under the authn verifier chain and
// pass the staff gate benefit-svc enforces on mutating routes.
func TestTokenVerifiesWithStaffRole(t *testing.T) {
	t.Setenv("SIGNING_SECRET", "test-secret-0123456789")
	t.Setenv("AUTH_DEV_MODE", "")
	iss, err := IssuerFromEnv()
	if err != nil {
		t.Fatalf("IssuerFromEnv: %v", err)
	}
	tok := iss.Token("tenant-a")
	claims, err := authn.NewVerifier("test-secret-0123456789").VerifyClaims(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.TenantID != "tenant-a" {
		t.Fatalf("tenant %q", claims.TenantID)
	}
	if !claims.HasStaffRole() {
		t.Fatal("service token must pass HasStaffRole (benefit-svc staff gates)")
	}
	if claims.Subject != "svc-temporal-worker" || claims.Actor != "svc-temporal-worker" {
		t.Fatalf("subject/actor: %+v", claims)
	}
	// Wrong secret must fail closed.
	if _, err := authn.NewVerifier("other-secret").VerifyClaims(tok); err == nil {
		t.Fatal("token verified under wrong secret")
	}
}

// Strict mode without SIGNING_SECRET must fail closed (production default).
func TestIssuerFromEnvFailClosed(t *testing.T) {
	t.Setenv("SIGNING_SECRET", "")
	t.Setenv("AUTH_DEV_MODE", "")
	if _, err := IssuerFromEnv(); err == nil {
		t.Fatal("expected error without secret in strict mode")
	}
}

// AUTH_DEV_MODE=true falls back to the shared dev secret, matching the
// services' own dev defaults.
func TestIssuerFromEnvDevMode(t *testing.T) {
	t.Setenv("SIGNING_SECRET", "")
	t.Setenv("AUTH_DEV_MODE", "true")
	iss, err := IssuerFromEnv()
	if err != nil {
		t.Fatalf("IssuerFromEnv dev mode: %v", err)
	}
	if _, err := authn.NewVerifier(devSigningSecret).VerifyClaims(iss.Token("t1")); err != nil {
		t.Fatalf("dev token must verify under the shared dev secret: %v", err)
	}
}

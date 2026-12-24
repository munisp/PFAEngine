package main

import (
	"testing"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/statement"
)

func envFrom(pairs map[string]string) func(string) string {
	return func(k string) string { return pairs[k] }
}

func TestSigningSecretFromEnv_UsesConfiguredSecret(t *testing.T) {
	got, err := signingSecretFromEnv(envFrom(map[string]string{
		"STATEMENT_SIGNING_SECRET": "prod-secret-0123456789",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(got) != "prod-secret-0123456789" {
		t.Fatalf("got %q", got)
	}
}

func TestSigningSecretFromEnv_FailsClosedWithoutDevMode(t *testing.T) {
	for _, devMode := range []string{"", "false", "TRUE", "1", "yes"} {
		if _, err := signingSecretFromEnv(envFrom(map[string]string{"AUTH_DEV_MODE": devMode})); err == nil {
			t.Fatalf("AUTH_DEV_MODE=%q: expected fail-closed error, got nil", devMode)
		}
	}
}

func TestSigningSecretFromEnv_DevModeFallsBackWithDefault(t *testing.T) {
	got, err := signingSecretFromEnv(envFrom(map[string]string{"AUTH_DEV_MODE": "true"}))
	if err != nil {
		t.Fatalf("dev mode should fall back, got error: %v", err)
	}
	if string(got) != devStatementSigningSecret {
		t.Fatalf("dev fallback = %q, want the documented dev secret", got)
	}
}

// Regression: the dev fallback must remain byte-identical to the previous
// hardcoded secret so existing signed statements still verify in dev.
func TestDevFallbackSecretBackwardsCompatible(t *testing.T) {
	if devStatementSigningSecret != "dev-statement-signing-secret" {
		t.Fatalf("dev secret changed; previously signed dev statements no longer verify")
	}
	code := statement.Sign([]byte(devStatementSigningSecret), "t1", "RSA-1", "2024-01", money.NGN(0))
	if !statement.Verify([]byte(devStatementSigningSecret), "t1", "RSA-1", "2024-01", money.NGN(0), code) {
		t.Fatal("sign/verify round-trip with dev secret failed")
	}
}

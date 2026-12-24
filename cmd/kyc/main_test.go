package main

import "testing"

func envFrom(pairs map[string]string) func(string) string {
	return func(k string) string { return pairs[k] }
}

func TestSmileIDCreds_CanonicalNames(t *testing.T) {
	p, k, u := smileIDCreds(envFrom(map[string]string{
		"SMILE_ID_PARTNER_ID": "p-1", "SMILE_ID_API_KEY": "k-1",
		"SMILE_ID_BASE_URL": "https://testapi.smileidentity.com/v1",
	}))
	if p != "p-1" || k != "k-1" || u != "https://testapi.smileidentity.com/v1" {
		t.Fatalf("got (%q,%q,%q)", p, k, u)
	}
}

func TestSmileIDCreds_LegacyFallback(t *testing.T) {
	p, k, u := smileIDCreds(envFrom(map[string]string{
		"SMILEID_PARTNER_ID": "p-leg", "SMILEID_API_KEY": "k-leg",
		"SMILEID_BASE_URL": "https://legacy.example/v2",
	}))
	if p != "p-leg" || k != "k-leg" || u != "https://legacy.example/v2" {
		t.Fatalf("legacy fallback got (%q,%q,%q)", p, k, u)
	}
}

func TestSmileIDCreds_CanonicalWinsOverLegacy(t *testing.T) {
	p, k, _ := smileIDCreds(envFrom(map[string]string{
		"SMILE_ID_PARTNER_ID": "p-new", "SMILE_ID_API_KEY": "k-new",
		"SMILEID_PARTNER_ID": "p-leg", "SMILEID_API_KEY": "k-leg",
	}))
	if p != "p-new" || k != "k-new" {
		t.Fatalf("canonical must win, got (%q,%q)", p, k)
	}
}

// Partial migration: canonical key set, legacy partner id still fills the
// gap (and triggers the deprecation warning at runtime).
func TestSmileIDCreds_MixedPartialFallback(t *testing.T) {
	p, k, _ := smileIDCreds(envFrom(map[string]string{
		"SMILE_ID_API_KEY": "k-new", "SMILEID_PARTNER_ID": "p-leg",
	}))
	if p != "p-leg" || k != "k-new" {
		t.Fatalf("mixed fallback got (%q,%q)", p, k)
	}
}

func TestSmileIDCreds_DefaultsWhenUnset(t *testing.T) {
	p, k, u := smileIDCreds(envFrom(map[string]string{}))
	if p != "" || k != "" {
		t.Fatalf("expected empty creds, got (%q,%q)", p, k)
	}
	if u != defaultSmileIDBaseURL {
		t.Fatalf("default base URL = %q, want %q", u, defaultSmileIDBaseURL)
	}
	// Regression: default stays byte-identical to the previous hardcoded one.
	if defaultSmileIDBaseURL != "https://api.smileidentity.com/v2" {
		t.Fatalf("default Smile ID base URL changed")
	}
}

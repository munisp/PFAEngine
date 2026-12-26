package main

// Keycloak integration test on the WIRED staff-auth path: secure()
// composes the in-house HMAC verifier with the Keycloak OIDC alternative
// issuer (KEYCLOAK_ISSUER). Real RSA keys generated in-test; fake realm
// JWKS over httptest — no live Keycloak (docs/KEYCLOAK.md §Gaps).

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

// kcRealm is a fake Keycloak realm: one RSA signing key + JWKS endpoint.
type kcRealm struct {
	srv    *httptest.Server
	issuer string
	key    *rsa.PrivateKey
}

func newKCRealm(t *testing.T) *kcRealm {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	r := &kcRealm{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/staff/protocol/openid-connect/certs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": "kc-int-1", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
		}}})
	})
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	r.issuer = r.srv.URL + "/realms/staff"
	return r
}

// token mints a Keycloak-style RS256 access token for the realm.
func (r *kcRealm) token(t *testing.T, username string, roles []string) string {
	t.Helper()
	now := time.Now().Unix()
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "kc-int-1", "typ": "JWT"})
	body, _ := json.Marshal(map[string]any{
		"sub":                "user-" + username,
		"preferred_username": username,
		"iss":                r.issuer,
		"aud":                "pfaengine-staff",
		"exp":                now + 300,
		"nbf":                now - 5,
		"realm_access":       map[string]any{"roles": roles},
	})
	h := base64.RawURLEncoding.EncodeToString(hdr)
	p := base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(h + "." + p))
	sig, err := rsa.SignPKCS1v15(rand.Reader, r.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// TestKeycloakTokenPassesWiredAuthPath drives secure() (the production
// composition) with KEYCLOAK_ISSUER set: a Keycloak RS256 JWT must pass
// RequireAuth and reify into claims on the SAME contract as in-house
// tokens; the in-house HMAC token keeps working unchanged.
func TestKeycloakTokenPassesWiredAuthPath(t *testing.T) {
	realm := newKCRealm(t)
	t.Setenv("KEYCLOAK_ISSUER", realm.issuer)
	t.Setenv("KEYCLOAK_AUDIENCE", "pfaengine-staff")

	h := secure(authn.NewVerifier(authzSecret), false, authzMux())

	// 1. Keycloak JWT on a protected route -> 200.
	req := httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("Authorization", "Bearer "+realm.token(t, "ops@pfa.ng", []string{"OPS"}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("keycloak token: status = %d, want 200", rr.Code)
	}

	// 2. In-house HMAC token still passes (primary issuer untouched).
	req = httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("Authorization", "Bearer "+authzToken(t, "admin@pfa.ng", "t1"))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hmac token: status = %d, want 200", rr.Code)
	}

	// 3. Keycloak token without any mappable staff role -> 401 (fail closed).
	req = httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("Authorization", "Bearer "+realm.token(t, "nobody@pfa.ng", []string{"offline_access"}))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("roleless keycloak token: status = %d, want 401", rr.Code)
	}
}

// TestKeycloakDisabledKeepsStrictPath guards the default: with
// KEYCLOAK_ISSUER unset, a Keycloak-shaped JWT is just another bad token.
func TestKeycloakDisabledKeepsStrictPath(t *testing.T) {
	realm := newKCRealm(t)
	t.Setenv("KEYCLOAK_ISSUER", "")
	t.Setenv("KEYCLOAK_AUDIENCE", "")

	h := secure(authn.NewVerifier(authzSecret), false, authzMux())

	req := httptest.NewRequest("GET", "/v1/tenants", nil)
	req.Header.Set("X-Tenant-ID", "t1")
	req.Header.Set("Authorization", "Bearer "+realm.token(t, "ops@pfa.ng", []string{"OPS"}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("keycloak token with validator disabled: status = %d, want 401", rr.Code)
	}
}

// Hermetic validator tests: real RSA keypairs generated in-test, a fake
// realm JWKS endpoint over httptest. No live Keycloak required; the live
// container run is queued (docs/KEYCLOAK.md §Gaps).
package keycloak

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

const (
	testIssuer = "http://keycloak.test/realms/staff"
	testAud    = "pfaengine-staff"
)

// testKey is an in-test RSA signing key with its JWK projection.
type testKey struct {
	priv *rsa.PrivateKey
	kid  string
}

func newTestKey(t *testing.T, kid string) *testKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &testKey{priv: priv, kid: kid}
}

func (k *testKey) jwk() map[string]any {
	return map[string]any{
		"kty": "RSA",
		"kid": k.kid,
		"alg": "RS256",
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(k.priv.PublicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.priv.PublicKey.E)).Bytes()),
	}
}

// sign mints a compact RS256 JWT over claims with the key's kid.
func (k *testKey) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": k.kid, "typ": "JWT"})
	body, _ := json.Marshal(claims)
	h := base64.RawURLEncoding.EncodeToString(hdr)
	p := base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(h + "." + p))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// validClaims returns a well-formed claim set for the test realm.
func validClaims() map[string]any {
	now := time.Now().Unix()
	return map[string]any{
		"sub":                "f47ac10b-58cc-4372-a567-0e02b2c3d479",
		"preferred_username": "ada@pfa.ng",
		"iss":                testIssuer,
		"aud":                testAud,
		"exp":                now + 300,
		"nbf":                now - 5,
		"iat":                now - 5,
		"realm_access":       map[string]any{"roles": []string{"OPS", "offline_access"}},
	}
}

// jwksServer serves the given keys on the realm certs path and counts
// requests (for cache/single-flight/negative-cache assertions).
type jwksServer struct {
	srv  *httptest.Server
	hits atomic.Int64
	down atomic.Bool
	mu   sync.Mutex
	keys []*testKey
}

func newJwksServer(t *testing.T, keys ...*testKey) *jwksServer {
	t.Helper()
	js := &jwksServer{keys: keys}
	js.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		js.hits.Add(1)
		if js.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/certs") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		js.mu.Lock()
		jwks := make([]map[string]any, 0, len(js.keys))
		for _, k := range js.keys {
			jwks = append(jwks, k.jwk())
		}
		js.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": jwks})
	}))
	t.Cleanup(js.srv.Close)
	return js
}

func (js *jwksServer) setKeys(keys ...*testKey) {
	js.mu.Lock()
	js.keys = keys
	js.mu.Unlock()
}

// newValidator builds a Validator against the fake JWKS endpoint; the
// issuer CLAIM stays testIssuer — only the certs URL is redirected.
func newValidator(t *testing.T, js *jwksServer) *Validator {
	t.Helper()
	v := NewValidator(Config{Issuer: testIssuer, Audience: testAud})
	// Point the fetcher at the httptest server while keeping the real
	// issuer URL for the iss claim check.
	v.jwks.url = js.srv.URL + "/realms/staff/protocol/openid-connect/certs"
	return v
}

func TestValidTokenMapsClaims(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	claims, err := v.VerifyClaims(k.sign(t, validClaims()))
	if err != nil {
		t.Fatalf("VerifyClaims: %v", err)
	}
	if claims.Actor != "ada@pfa.ng" {
		t.Fatalf("Actor = %q, want preferred_username", claims.Actor)
	}
	if claims.Subject != "f47ac10b-58cc-4372-a567-0e02b2c3d479" {
		t.Fatalf("Subject = %q, want sub", claims.Subject)
	}
	if len(claims.Roles) != 1 || claims.Roles[0] != authn.RoleOps {
		t.Fatalf("Roles = %v, want [OPS] (offline_access dropped)", claims.Roles)
	}
	if len(claims.RSAIDs) != 0 {
		t.Fatalf("RSAIDs = %v, want empty (staff token, fail closed)", claims.RSAIDs)
	}
	if !claims.HasStaffRole() {
		t.Fatal("HasStaffRole = false for OPS token")
	}
}

func TestActorFallsBackToSub(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	delete(c, "preferred_username")
	claims, err := v.VerifyClaims(k.sign(t, c))
	if err != nil {
		t.Fatalf("VerifyClaims: %v", err)
	}
	if claims.Actor != claims.Subject {
		t.Fatalf("Actor = %q, want sub fallback %q", claims.Actor, claims.Subject)
	}
}

func TestWrongAudienceDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	c["aud"] = "other-client"
	if _, err := v.VerifyClaims(k.sign(t, c)); !errors.Is(err, ErrBadAudience) {
		t.Fatalf("err = %v, want ErrBadAudience", err)
	}
}

func TestAudienceArrayAccepted(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	c["aud"] = []string{"other", testAud}
	if _, err := v.VerifyClaims(k.sign(t, c)); err != nil {
		t.Fatalf("aud array containing client: %v", err)
	}
}

func TestWrongIssuerDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	c["iss"] = "http://evil.test/realms/staff"
	if _, err := v.VerifyClaims(k.sign(t, c)); !errors.Is(err, ErrBadIssuer) {
		t.Fatalf("err = %v, want ErrBadIssuer", err)
	}
}

func TestExpiredDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	c["exp"] = time.Now().Unix() - 60
	if _, err := v.VerifyClaims(k.sign(t, c)); !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
}

func TestNotYetValidDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	c["nbf"] = time.Now().Unix() + 300
	if _, err := v.VerifyClaims(k.sign(t, c)); !errors.Is(err, ErrNotYetValid) {
		t.Fatalf("err = %v, want ErrNotYetValid", err)
	}
}

func TestBadSignatureDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	other := newTestKey(t, "k1") // same kid, different key material
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	if _, err := v.VerifyClaims(other.sign(t, validClaims())); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("err = %v, want ErrBadSignature", err)
	}
}

func TestNonRS256Denied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	hdr, _ := json.Marshal(map[string]any{"alg": "HS256", "kid": "k1"})
	body, _ := json.Marshal(validClaims())
	tok := base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(body) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig"))
	if _, err := v.VerifyClaims(tok); !errors.Is(err, ErrBadAlg) {
		t.Fatalf("err = %v, want ErrBadAlg", err)
	}
}

func TestUnknownKidDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	stranger := newTestKey(t, "k-unknown")
	if _, err := v.VerifyClaims(stranger.sign(t, validClaims())); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("err = %v, want ErrKeyNotFound", err)
	}
}

// Rotation: the realm starts serving a new key; a token signed with the
// new kid must verify (cache refresh on unknown kid), and tokens signed
// with the retired key must then fail.
func TestKidRotation(t *testing.T) {
	old := newTestKey(t, "k-old")
	js := newJwksServer(t, old)
	v := newValidator(t, js)

	if _, err := v.VerifyClaims(old.sign(t, validClaims())); err != nil {
		t.Fatalf("pre-rotation: %v", err)
	}
	// Realm rotates: new key appears, old key retired.
	rot := newTestKey(t, "k-new")
	js.setKeys(rot)

	if _, err := v.VerifyClaims(rot.sign(t, validClaims())); err != nil {
		t.Fatalf("post-rotation new kid: %v (cache should refresh on unknown kid)", err)
	}
	if _, err := v.VerifyClaims(old.sign(t, validClaims())); err == nil {
		t.Fatal("retired key still verifies after rotation")
	}
}

func TestJWKSDownFailsClosedAndNegativeCaches(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	js.down.Store(true) // Keycloak unreachable from the start
	v := newValidator(t, js)

	if _, err := v.VerifyClaims(k.sign(t, validClaims())); err == nil {
		t.Fatal("expected deny with JWKS endpoint down")
	}
	hits1 := js.hits.Load()
	// Within the negative-cache window the validator must NOT refetch.
	for i := 0; i < 3; i++ {
		if _, err := v.VerifyClaims(k.sign(t, validClaims())); err == nil {
			t.Fatal("expected deny while JWKS down")
		}
	}
	if got := js.hits.Load(); got != hits1 {
		t.Fatalf("JWKS refetched during negative-cache window: hits %d -> %d", hits1, got)
	}
}

func TestTTLCacheAvoidsRefetch(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	tok := k.sign(t, validClaims())
	for i := 0; i < 5; i++ {
		if _, err := v.VerifyClaims(tok); err != nil {
			t.Fatalf("verify %d: %v", i, err)
		}
	}
	if got := js.hits.Load(); got != 1 {
		t.Fatalf("JWKS hits = %d, want 1 (TTL cache)", got)
	}
}

func TestSingleFlightRefresh(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	tok := k.sign(t, validClaims())
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.VerifyClaims(tok)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent verify: %v", err)
		}
	}
	if got := js.hits.Load(); got != 1 {
		t.Fatalf("JWKS hits = %d, want 1 (single-flight refresh)", got)
	}
}

func TestMalformedTokensDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	for _, tok := range []string{
		"",
		"onlyone",
		"two.parts",
		"a.b.c.d",
		"@@.@@.@@",
		base64.RawURLEncoding.EncodeToString([]byte("notjson")) + ".x.y",
	} {
		if _, err := v.VerifyClaims(tok); err == nil {
			t.Fatalf("token %q unexpectedly verified", tok)
		}
	}
}

func TestNoStaffRoleDenied(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	v := newValidator(t, js)

	c := validClaims()
	c["realm_access"] = map[string]any{"roles": []string{"offline_access", "uma_authorization"}}
	if _, err := v.VerifyClaims(k.sign(t, c)); !errors.Is(err, ErrNoStaffRole) {
		t.Fatalf("err = %v, want ErrNoStaffRole", err)
	}
}

func TestRoleMappingTable(t *testing.T) {
	cases := []struct {
		in   []string
		want []authn.Role
	}{
		{nil, nil},
		{[]string{"offline_access"}, nil},
		{[]string{"TENANT_ADMIN"}, []authn.Role{authn.RoleTenantAdmin}},
		{[]string{"ADMIN"}, []authn.Role{authn.Role("ADMIN")}},
		{[]string{"OPS"}, []authn.Role{authn.RoleOps}},
		{[]string{"COMPLIANCE"}, []authn.Role{authn.RoleCompliance}},
		{[]string{"STAFF"}, []authn.Role{authn.Role("STAFF")}},
		{[]string{"AUDITOR"}, []authn.Role{authn.RoleAuditor}},
		// Unknown roles dropped, platform roles deduped, case-insensitive.
		{[]string{"ops", "OPS", "made-up", "auditor"},
			[]authn.Role{authn.RoleOps, authn.RoleAuditor}},
		// Member-facing platform roles are NOT grantable via Keycloak.
		{[]string{"MEMBER", "EMPLOYER"}, nil},
	}
	for _, tc := range cases {
		got := MapRealmRoles(tc.in)
		if len(got) != len(tc.want) {
			t.Fatalf("MapRealmRoles(%v) = %v, want %v", tc.in, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("MapRealmRoles(%v) = %v, want %v", tc.in, got, tc.want)
			}
		}
	}
}

// --- composition (fallback verifier) ------------------------------------

const hmacSecret = "composition-test-secret"

func hmacToken(t *testing.T, email string) string {
	t.Helper()
	svc := authn.NewService(hmacSecret)
	if _, err := svc.CreateAccount("demo", email, "pw", authn.RoleTenantAdmin); err != nil {
		t.Fatal(err)
	}
	tok, err := svc.Login(email, "pw", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestDisabledConfigPassesThrough(t *testing.T) {
	primary := authn.NewVerifier(hmacSecret)
	v := NewVerifier(primary, Config{}) // KEYCLOAK_ISSUER unset
	tok := hmacToken(t, "admin@pfa.ng")

	claims, err := v.VerifyClaims(tok)
	if err != nil {
		t.Fatalf("disabled config must pass through to primary: %v", err)
	}
	if claims.Actor != "admin@pfa.ng" {
		t.Fatalf("Actor = %q", claims.Actor)
	}
	// And a Keycloak-shaped token is DENIED (validator off).
	k := newTestKey(t, "k1")
	if _, err := v.VerifyClaims(k.sign(t, validClaims())); err == nil {
		t.Fatal("JWT verified while validator disabled")
	}
}

func TestFallbackVerifierBothIssuers(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJwksServer(t, k)
	cfg := Config{Issuer: testIssuer, Audience: testAud}
	primary := authn.NewVerifier(hmacSecret)
	fv := NewVerifier(primary, cfg).(fallbackVerifier)
	fv.kc.jwks.url = js.srv.URL + "/realms/staff/protocol/openid-connect/certs"
	v := authn.Verifier(fv)

	// In-house HMAC token: verified by the primary, Keycloak untouched.
	claims, err := v.VerifyClaims(hmacToken(t, "admin@pfa.ng"))
	if err != nil {
		t.Fatalf("HMAC token via fallback: %v", err)
	}
	if !claims.HasStaffRole() {
		t.Fatal("HMAC claims lost staff role")
	}
	if got := js.hits.Load(); got != 0 {
		t.Fatalf("HMAC path hit Keycloak JWKS %d times", got)
	}

	// Keycloak JWT: HMAC fails, Keycloak path verifies + maps roles.
	kcClaims, err := v.VerifyClaims(k.sign(t, validClaims()))
	if err != nil {
		t.Fatalf("Keycloak token via fallback: %v", err)
	}
	if kcClaims.Actor != "ada@pfa.ng" || len(kcClaims.Roles) != 1 || kcClaims.Roles[0] != authn.RoleOps {
		t.Fatalf("Keycloak claims = %+v", kcClaims)
	}

	// Garbage: denied.
	if _, err := v.VerifyClaims("garbage"); err == nil {
		t.Fatal("garbage token verified")
	}
	// Forged JWT (no matching kid): denied.
	stranger := newTestKey(t, "k-forged")
	if _, err := v.VerifyClaims(stranger.sign(t, validClaims())); err == nil {
		t.Fatal("forged JWT verified")
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("KEYCLOAK_ISSUER", "")
	t.Setenv("KEYCLOAK_AUDIENCE", "")
	if ConfigFromEnv().Enabled() {
		t.Fatal("empty KEYCLOAK_ISSUER must disable the validator")
	}
	t.Setenv("KEYCLOAK_ISSUER", "http://keycloak:8080/realms/staff")
	t.Setenv("KEYCLOAK_AUDIENCE", "pfaengine-staff")
	cfg := ConfigFromEnv()
	if !cfg.Enabled() {
		t.Fatal("KEYCLOAK_ISSUER set but validator disabled")
	}
	if cfg.Audience != "pfaengine-staff" {
		t.Fatalf("Audience = %q", cfg.Audience)
	}
}

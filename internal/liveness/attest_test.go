// attest_test.go — Wave 30 (Track C) hermetic tests for the device-
// attestation seam. NO live calls: Play Integrity keys come from an
// httptest JWKS server with generated RSA keys; Apple App Attest fixtures
// use a generated test CA chain pinned via AttestConfig.AppleRootPEM.
package liveness

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
	"github.com/munisp/pfaengine/internal/persist/persisttest"
)

// ---------------------------------------------------------------------------
// Play Integrity fixtures
// ---------------------------------------------------------------------------

const testPlayPackage = "com.example.pfa"

// playFixture is a generated RSA signing key plus an httptest JWKS server.
type playFixture struct {
	key *rsa.PrivateKey
	kid string
	srv *httptest.Server
	// hits counts JWKS fetches (single-flight / negative-cache assertions).
	hits *int64
	// extraKeys lets rotation tests serve additional keys after boot.
	mu   sync.Mutex
	keys map[string]*rsa.PublicKey
}

func newPlayFixture(t *testing.T) *playFixture {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &playFixture{key: key, kid: "k1", hits: new(int64), keys: map[string]*rsa.PublicKey{}}
	f.keys["k1"] = &key.PublicKey
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(f.hits, 1)
		f.mu.Lock()
		defer f.mu.Unlock()
		doc := map[string]any{"keys": []map[string]any{}}
		for kid, pub := range f.keys {
			doc["keys"] = append(doc["keys"].([]map[string]any), map[string]any{
				"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// rotate swaps the served key set (kid-rotation refresh test).
func (f *playFixture) rotate(kid string, pub *rsa.PublicKey) {
	f.mu.Lock()
	f.keys = map[string]*rsa.PublicKey{kid: pub}
	f.mu.Unlock()
}

// mintPlayJWT builds a signed Play-Integrity-shaped verdict JWT. mut, when
// non-nil, adjusts the claims before signing (wrong aud, expired, ...).
func (f *playFixture) mintPlayJWT(t *testing.T, nonce string, now time.Time, mut func(map[string]any)) string {
	t.Helper()
	claims := map[string]any{
		"aud": testPlayPackage,
		"exp": now.Add(5 * time.Minute).Unix(),
		"iat": now.Unix(),
		"requestDetails": map[string]any{
			"requestPackageName": testPlayPackage,
			"nonce":              base64.StdEncoding.EncodeToString([]byte(nonce)),
			"timestampMillis":    now.UnixMilli(),
		},
		"appIntegrity": map[string]any{
			"appRecognitionVerdict": "PLAY_RECOGNIZED",
			"packageName":           testPlayPackage,
		},
		"deviceIntegrity": map[string]any{
			"deviceRecognitionVerdict": []string{"MEETS_DEVICE_INTEGRITY"},
		},
		"accountDetails": map[string]any{"appLicensingVerdict": "LICENSED"},
	}
	if mut != nil {
		mut(claims)
	}
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": f.kid})
	body, _ := json.Marshal(claims)
	h64 := base64.RawURLEncoding.EncodeToString(hdr)
	b64 := base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(h64 + "." + b64))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return h64 + "." + b64 + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func playVerifierConfig(mode AttestMode, jwksURL string) AttestConfig {
	return AttestConfig{
		Mode:        mode,
		Skew:        time.Minute,
		PlayPackage: testPlayPackage,
		PlayJWKSURL: jwksURL,
	}
}

func TestPlayIntegrityValid(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	now := time.Now().UTC()
	tok := f.mintPlayJWT(t, "nonce-abc", now, nil)
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "nonce-abc")
	if av.Outcome != AttestOutcomePassed || av.Provider != AttestProviderPlayIntegrity {
		t.Fatalf("expected passed verdict, got %+v", av)
	}
	if atomic.LoadInt64(f.hits) != 1 {
		t.Fatalf("expected exactly one JWKS fetch, got %d", atomic.LoadInt64(f.hits))
	}
	// Cache hit: a second verify reuses the cached key (no refetch).
	tok2 := f.mintPlayJWT(t, "nonce-xyz", now, nil)
	if av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok2}, "nonce-xyz"); av.Outcome != AttestOutcomePassed {
		t.Fatalf("second verify should pass, got %+v", av)
	}
	if atomic.LoadInt64(f.hits) != 1 {
		t.Fatalf("TTL cache should suppress refetch, hits=%d", atomic.LoadInt64(f.hits))
	}
}

func TestPlayIntegrityWrongAud(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	tok := f.mintPlayJWT(t, "n", time.Now().UTC(), func(c map[string]any) {
		c["aud"] = "com.evil.clone"
	})
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonAudMismatch {
		t.Fatalf("expected aud_mismatch, got %+v", av)
	}
}

func TestPlayIntegrityPackageMismatch(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	tok := f.mintPlayJWT(t, "n", time.Now().UTC(), func(c map[string]any) {
		c["requestDetails"] = map[string]any{
			"requestPackageName": "com.evil.clone",
			"nonce":              base64.StdEncoding.EncodeToString([]byte("n")),
		}
	})
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonPackageMismatch {
		t.Fatalf("expected package_mismatch, got %+v", av)
	}
}

func TestPlayIntegrityExpired(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	now := time.Now().UTC()
	tok := f.mintPlayJWT(t, "n", now, func(c map[string]any) {
		c["exp"] = now.Add(-10 * time.Minute).Unix()
		c["iat"] = now.Add(-15 * time.Minute).Unix()
	})
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonExpired {
		t.Fatalf("expected token_expired, got %+v", av)
	}
}

func TestPlayIntegrityFutureIat(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	now := time.Now().UTC()
	tok := f.mintPlayJWT(t, "n", now, func(c map[string]any) {
		c["iat"] = now.Add(10 * time.Minute).Unix()
	})
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonFuture {
		t.Fatalf("expected issued_in_future, got %+v", av)
	}
}

func TestPlayIntegrityBadNonce(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	tok := f.mintPlayJWT(t, "other-nonce", time.Now().UTC(), nil)
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "expected-nonce")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonNonceMismatch {
		t.Fatalf("expected nonce_mismatch, got %+v", av)
	}
}

// TestPlayIntegrityRevokedKey covers a token signed by a key that is NOT in
// the served JWKS (kid unknown after refresh — the closest JWKS analogue of
// a revoked/untrusted signing key), and a token whose signature does not
// verify under the served key (tampered / wrong key material).
func TestPlayIntegrityRevokedKey(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))

	// (a) Unknown kid: the "revoked" key is absent from the JWKS even after
	// a refresh.
	rogue, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g2 := &playFixture{key: rogue, kid: "revoked-kid"}
	tok := g2.mintPlayJWT(t, "n", time.Now().UTC(), nil)
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonUnknownKey {
		t.Fatalf("expected unknown_signing_key, got %+v", av)
	}

	// (b) Known kid but the signature was made by different key material.
	g3 := &playFixture{key: rogue, kid: "k1"}
	tok2 := g3.mintPlayJWT(t, "n", time.Now().UTC(), nil)
	av = v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok2}, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonBadSignature {
		t.Fatalf("expected bad_signature, got %+v", av)
	}
}

func TestPlayIntegrityVerdictSemantics(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	now := time.Now().UTC()

	// App not recognized.
	tok := f.mintPlayJWT(t, "n", now, func(c map[string]any) {
		c["appIntegrity"] = map[string]any{"appRecognitionVerdict": "UNRECOGNIZED_VERSION"}
	})
	if av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n"); av.Reason != piReasonAppUnrecognized {
		t.Fatalf("expected app_not_recognized, got %+v", av)
	}

	// Device integrity unmet.
	tok = f.mintPlayJWT(t, "n", now, func(c map[string]any) {
		c["deviceIntegrity"] = map[string]any{"deviceRecognitionVerdict": []string{"MEETS_BASIC_INTEGRITY"}}
	})
	if av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n"); av.Reason != piReasonDeviceIntegrity {
		t.Fatalf("expected device_integrity_unmet, got %+v", av)
	}

	// Licensing optional by default (UNLICENSED tolerated)...
	tok = f.mintPlayJWT(t, "n", now, func(c map[string]any) {
		c["accountDetails"] = map[string]any{"appLicensingVerdict": "UNLICENSED"}
	})
	if av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n"); av.Outcome != AttestOutcomePassed {
		t.Fatalf("licensing should be optional by default, got %+v", av)
	}
	// ...but enforced when PLAY_INTEGRITY_REQUIRE_LICENSED is on.
	cfg := playVerifierConfig(AttestReport, f.srv.URL)
	cfg.PlayRequireLicensed = true
	v2 := NewAttestVerifier(cfg)
	if av := v2.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n"); av.Reason != piReasonLicensing {
		t.Fatalf("expected licensing_verdict, got %+v", av)
	}
}

func TestPlayIntegrityKeyRotation(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	now := time.Now().UTC()

	// Unknown kid triggers exactly one refresh; still unknown -> denied.
	g2 := &playFixture{key: f.key, kid: "k2"}
	tok := g2.mintPlayJWT(t, "n", now, nil)
	if av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n"); av.Reason != piReasonUnknownKey {
		t.Fatalf("expected unknown_signing_key pre-rotation, got %+v", av)
	}
	// Rotate the served set to k2: the next verify refreshes and passes.
	f.rotate("k2", &f.key.PublicKey)
	if av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n"); av.Outcome != AttestOutcomePassed {
		t.Fatalf("expected pass after rotation, got %+v", av)
	}
}

func TestPlayIntegrityJWKSFailureNegativeCache(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	v := NewAttestVerifier(playVerifierConfig(AttestReport, srv.URL))
	// Header decodes to {"alg":"RS256","kid":"k1"}; the body is junk but
	// the key lookup (and its failure) must happen first.
	att := Attestation{Provider: AttestProviderPlayIntegrity, Token: "eyJhbGciOiJSUzI1NiIsImtpZCI6ImsxIn0.e30.c2ln"}
	av := v.Verify(context.Background(), att, "n")
	if av.Outcome != AttestOutcomeFailed || av.Reason != piReasonKeyFetchFailed {
		t.Fatalf("expected key_fetch_failed, got %+v", av)
	}
	// Immediate retry is suppressed by the negative cache (no new fetch).
	av = v.Verify(context.Background(), att, "n")
	if av.Reason != piReasonKeyFetchFailed {
		t.Fatalf("expected key_fetch_failed, got %+v", av)
	}
	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("negative cache should suppress refetch, hits=%d", got)
	}
}

func TestPlayIntegrityJWKSSingleFlight(t *testing.T) {
	f := newPlayFixture(t)
	v := NewAttestVerifier(playVerifierConfig(AttestReport, f.srv.URL))
	now := time.Now().UTC()
	tok := f.mintPlayJWT(t, "n", now, nil)
	const n = 16
	var wg sync.WaitGroup
	verdicts := make([]AttestVerdict, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			verdicts[i] = v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: tok}, "n")
		}(i)
	}
	wg.Wait()
	for i, av := range verdicts {
		if av.Outcome != AttestOutcomePassed {
			t.Fatalf("goroutine %d: expected pass, got %+v", i, av)
		}
	}
	if got := atomic.LoadInt64(f.hits); got != 1 {
		t.Fatalf("single-flight should dedupe the cold-start fetch, hits=%d", got)
	}
}

func TestPlayIntegrityUnconfigured(t *testing.T) {
	// Verifier built without any provider config: every verdict is
	// "unconfigured" — require mode maps this to 503.
	v := NewAttestVerifier(AttestConfig{Mode: AttestRequire, Skew: time.Minute})
	av := v.Verify(context.Background(), Attestation{Provider: AttestProviderPlayIntegrity, Token: "a.b.c"}, "n")
	if av.Outcome != AttestOutcomeUnconfigured {
		t.Fatalf("expected unconfigured, got %+v", av)
	}
}

// ---------------------------------------------------------------------------
// Apple App Attest fixtures (generated test CA chain; the verifier root pin
// is overridden via AttestConfig.AppleRootPEM — tests only).
// ---------------------------------------------------------------------------

const testAppleAppID = "TEAMID1234.com.example.pfa"

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	der  []byte
}

func genTestCA(t *testing.T, cn string, parent *testCA) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	parentCert, parentKey := tmpl, key
	if parent != nil {
		parentCert, parentKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parentCert, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, der: der}
}

func (ca *testCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.der})
}

// appleFixture is a generated root+intermediate+leaf chain standing in for
// Apple's App Attest CA hierarchy.
type appleFixture struct {
	root, inter *testCA
	leafKey     *ecdsa.PrivateKey
	leafDER     []byte
	keyID       string // hex SHA-256 of the uncompressed SEC 1 point
	appID       string
}

func newAppleFixture(t *testing.T) *appleFixture {
	t.Helper()
	root := genTestCA(t, "Test App Attest Root CA", nil)
	inter := genTestCA(t, "Test App Attest CA 1", root)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "Test App Attest Leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, inter.cert, &leafKey.PublicKey, inter.key)
	if err != nil {
		t.Fatal(err)
	}
	keyID := sha256.Sum256(p256Point(&leafKey.PublicKey))
	return &appleFixture{
		root: root, inter: inter,
		leafKey: leafKey, leafDER: der,
		keyID: hex.EncodeToString(keyID[:]),
		appID: testAppleAppID,
	}
}

func (f *appleFixture) config(mode AttestMode) AttestConfig {
	return AttestConfig{
		Mode:         mode,
		Skew:         time.Minute,
		AppleAppID:   f.appID,
		AppleRootPEM: f.root.pem(),
	}
}

func (f *appleFixture) authData(counter uint32) []byte {
	out := make([]byte, 37)
	rp := sha256.Sum256([]byte(f.appID))
	copy(out, rp[:])
	out[32] = 0x01 // UP
	binary.BigEndian.PutUint32(out[33:37], counter)
	return out
}

func (f *appleFixture) authDataFor(appID string, counter uint32) []byte {
	out := make([]byte, 37)
	rp := sha256.Sum256([]byte(appID))
	copy(out, rp[:])
	out[32] = 0x01
	binary.BigEndian.PutUint32(out[33:37], counter)
	return out
}

// attestationObject builds the CBOR attestation object (fmt apple-appattest).
func (f *appleFixture) attestationObject(t *testing.T, counter uint32, receipt []byte) string {
	t.Helper()
	attStmt := map[string]any{
		"x5c": []any{f.leafDER, f.inter.der},
	}
	if receipt != nil {
		attStmt["receipt"] = receipt
	}
	obj, err := cborEncode(map[string]any{
		"fmt":      "apple-appattest",
		"attStmt":  attStmt,
		"authData": f.authData(counter),
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(obj)
}

// assertion builds a signed assertion for clientData=nonce.
func (f *appleFixture) assertion(t *testing.T, nonce string, counter uint32) string {
	t.Helper()
	authData := f.authData(counter)
	cdh := sha256.Sum256([]byte(nonce))
	digest := sha256.Sum256(append(append([]byte(nil), authData...), cdh[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, f.leafKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cborEncode(map[string]any{
		"authenticatorData": authData,
		"signature":         sig,
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(obj)
}

func TestAppAttestAttestationAndAssertion(t *testing.T) {
	f := newAppleFixture(t)
	cfg := f.config(AttestReport)
	v := NewAttestVerifier(cfg)
	nonce := "liveness-nonce-01"

	// Enrollment attestation (counter 1).
	att := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, []byte("fake-receipt-bytes"))}
	av := v.Verify(context.Background(), att, nonce)
	if av.Outcome != AttestOutcomePassed || av.Provider != AttestProviderAppAttest {
		t.Fatalf("attestation should pass, got %+v", av)
	}
	if len(av.KeyRef) != 16 {
		t.Fatalf("expected 16-char key reference, got %q", av.KeyRef)
	}

	// Ongoing assertion (counter 2), clientData bound to the nonce.
	assertion := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Assertion: f.assertion(t, nonce, 2), ClientData: base64.StdEncoding.EncodeToString([]byte(nonce))}
	av = v.Verify(context.Background(), assertion, nonce)
	if av.Outcome != AttestOutcomePassed {
		t.Fatalf("assertion should pass, got %+v", av)
	}
}

func TestAppAttestCounterReplayRejected(t *testing.T) {
	f := newAppleFixture(t)
	v := NewAttestVerifier(f.config(AttestReport))
	nonce := "n1"

	att := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 5, []byte("receipt"))}
	if av := v.Verify(context.Background(), att, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("first attestation should pass, got %+v", av)
	}
	// Tampered/replayed counter: re-presenting the SAME attestation object
	// must be rejected.
	if av := v.Verify(context.Background(), att, nonce); av.Reason != aaReasonCounterReplay {
		t.Fatalf("replayed counter should be rejected, got %+v", av)
	}
	// A lower counter must be rejected too.
	low := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 4, []byte("receipt"))}
	if av := v.Verify(context.Background(), low, nonce); av.Reason != aaReasonCounterReplay {
		t.Fatalf("lower counter should be rejected, got %+v", av)
	}
	// Assertions share the counter: replaying the same assertion is rejected.
	assertion := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Assertion: f.assertion(t, nonce, 6), ClientData: base64.StdEncoding.EncodeToString([]byte(nonce))}
	if av := v.Verify(context.Background(), assertion, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("assertion should pass, got %+v", av)
	}
	if av := v.Verify(context.Background(), assertion, nonce); av.Reason != aaReasonCounterReplay {
		t.Fatalf("replayed assertion should be rejected, got %+v", av)
	}
}

// TestAppAttestCounterPersistenceRestarts: counters (and the registered
// credential key) survive an engine restore via the snapshot framework, so
// a restart cannot silently rewind the replay window.
func TestAppAttestCounterPersistenceRestarts(t *testing.T) {
	f := newAppleFixture(t)
	store := persisttest.New()
	nonce := "n-persist"

	// Boot 1: enroll at counter 5 with the snapshot sink attached.
	v1 := NewAttestVerifier(f.config(AttestReport))
	v1.AttachSink(store)
	att := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 5, []byte("receipt"))}
	if av := v1.Verify(context.Background(), att, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("boot1 attestation should pass, got %+v", av)
	}

	// Boot 2: a fresh verifier restores from the same snapshot store.
	v2 := NewAttestVerifier(f.config(AttestReport))
	v2.AttachSink(store)
	if err := v2.Restore(store.LoadAll()); err != nil {
		t.Fatal(err)
	}
	// The replayed counter-5 attestation must now be rejected.
	if av := v2.Verify(context.Background(), att, nonce); av.Reason != aaReasonCounterReplay {
		t.Fatalf("restored counter should reject replay, got %+v", av)
	}
	// A higher counter passes...
	att6 := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 6, []byte("receipt"))}
	if av := v2.Verify(context.Background(), att6, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("higher counter should pass after restore, got %+v", av)
	}

	// Boot 3: restore again; the counter-6 high-water mark persists and the
	// registered key survived, so an assertion verifies without
	// re-attestation.
	v3 := NewAttestVerifier(f.config(AttestReport))
	v3.AttachSink(store)
	if err := v3.Restore(store.LoadAll()); err != nil {
		t.Fatal(err)
	}
	if av := v3.Verify(context.Background(), att6, nonce); av.Reason != aaReasonCounterReplay {
		t.Fatalf("round-trip must not rewind counter, got %+v", av)
	}
	assertion7 := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Assertion: f.assertion(t, nonce, 7), ClientData: base64.StdEncoding.EncodeToString([]byte(nonce))}
	if av := v3.Verify(context.Background(), assertion7, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("assertion should verify after key restore, got %+v", av)
	}
	// The snapshot must carry no attestation material — only the counter
	// and the public key point.
	for _, s := range store.LoadAll() {
		if s.Kind != attestCounterKind {
			t.Fatalf("unexpected snapshot kind %q", s.Kind)
		}
		if s.TenantID != attestSnapshotTenant || s.EntityID != f.keyID {
			t.Fatalf("unexpected snapshot coordinates %+v", s)
		}
	}
}

func TestAppAttestChainInvalid(t *testing.T) {
	f := newAppleFixture(t)
	other := newAppleFixture(t) // unrelated root
	// Verifier pins fixture f's root; attestation chains to `other`'s root.
	v := NewAttestVerifier(f.config(AttestReport))
	att := Attestation{Provider: AttestProviderAppAttest, KeyID: other.keyID,
		Object: other.attestationObject(t, 1, []byte("receipt"))}
	if av := v.Verify(context.Background(), att, "n"); av.Reason != aaReasonChain {
		t.Fatalf("foreign chain should be rejected, got %+v", av)
	}
}

// TestAppAttestEmbeddedRootParses: the pinned Apple root CA parses and, of
// course, does not trust a generated test chain (fail closed).
func TestAppAttestEmbeddedRootParses(t *testing.T) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(appleAppAttestRootCAPEM)) {
		t.Fatal("embedded Apple App Attestation root CA must parse")
	}
	f := newAppleFixture(t)
	cfg := f.config(AttestReport)
	cfg.AppleRootPEM = nil // use the embedded Apple pin
	v := NewAttestVerifier(cfg)
	att := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, []byte("receipt"))}
	if av := v.Verify(context.Background(), att, "n"); av.Reason != aaReasonChain {
		t.Fatalf("test chain must NOT verify against the real Apple pin, got %+v", av)
	}
}

func TestAppAttestMisconfiguredRootFailsClosed(t *testing.T) {
	f := newAppleFixture(t)
	cfg := f.config(AttestReport)
	cfg.AppleRootPEM = []byte("not a pem")
	v := NewAttestVerifier(cfg)
	att := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, []byte("receipt"))}
	if av := v.Verify(context.Background(), att, "n"); av.Reason != aaReasonChain {
		t.Fatalf("bad root pin must fail closed, got %+v", av)
	}
}

func TestAppAttestNegativePaths(t *testing.T) {
	f := newAppleFixture(t)
	nonce := "np"

	cases := []struct {
		name   string
		mutate func() Attestation
		reason string
	}{
		{"bad fmt", func() Attestation {
			obj, _ := cborEncode(map[string]any{"fmt": "packed", "attStmt": map[string]any{}, "authData": f.authData(1)})
			return Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID, Object: base64.StdEncoding.EncodeToString(obj)}
		}, aaReasonBadFmt},
		{"receipt missing", func() Attestation {
			return Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID, Object: f.attestationObject(t, 1, nil)}
		}, aaReasonReceiptMissing},
		{"rp id mismatch", func() Attestation {
			obj, _ := cborEncode(map[string]any{
				"fmt": "apple-appattest",
				"attStmt": map[string]any{
					"x5c":     []any{f.leafDER, f.inter.der},
					"receipt": []byte("receipt"),
				},
				"authData": f.authDataFor("WRONGTEAM.com.evil.app", 1),
			})
			return Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID, Object: base64.StdEncoding.EncodeToString(obj)}
		}, aaReasonRPIDMismatch},
		{"key id mismatch", func() Attestation {
			wrong := sha256.Sum256([]byte("some other key"))
			return Attestation{Provider: AttestProviderAppAttest, KeyID: hex.EncodeToString(wrong[:]),
				Object: f.attestationObject(t, 1, []byte("receipt"))}
		}, aaReasonKeyIDMismatch},
		{"malformed object", func() Attestation {
			return Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID, Object: base64.StdEncoding.EncodeToString([]byte{0xff, 0x00})}
		}, aaReasonMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := NewAttestVerifier(f.config(AttestReport))
			if av := v.Verify(context.Background(), tc.mutate(), nonce); av.Reason != tc.reason {
				t.Fatalf("expected %s, got %+v", tc.reason, av)
			}
		})
	}
}

func TestAppAttestAssertionNegativePaths(t *testing.T) {
	f := newAppleFixture(t)
	v := NewAttestVerifier(f.config(AttestReport))
	nonce := "an1"
	// Enroll.
	att := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, []byte("receipt"))}
	if av := v.Verify(context.Background(), att, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("enroll: %+v", av)
	}

	// Unknown keyId.
	unknown := sha256.Sum256([]byte("never enrolled"))
	bad := Attestation{Provider: AttestProviderAppAttest, KeyID: hex.EncodeToString(unknown[:]),
		Assertion: f.assertion(t, nonce, 2), ClientData: base64.StdEncoding.EncodeToString([]byte(nonce))}
	if av := v.Verify(context.Background(), bad, nonce); av.Reason != aaReasonUnknownKey {
		t.Fatalf("expected unknown_key_id, got %+v", av)
	}

	// clientData not bound to the nonce.
	bad = Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Assertion:  f.assertion(t, "different-nonce", 2),
		ClientData: base64.StdEncoding.EncodeToString([]byte("different-nonce"))}
	if av := v.Verify(context.Background(), bad, nonce); av.Reason != aaReasonClientData {
		t.Fatalf("expected client_data_not_nonce_bound, got %+v", av)
	}

	// Bad signature (signed by a different key) must NOT burn the counter.
	rogueKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	authData := f.authData(2)
	cdh := sha256.Sum256([]byte(nonce))
	digest := sha256.Sum256(append(append([]byte(nil), authData...), cdh[:]...))
	rogueSig, _ := ecdsa.SignASN1(rand.Reader, rogueKey, digest[:])
	obj, _ := cborEncode(map[string]any{"authenticatorData": authData, "signature": rogueSig})
	bad = Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Assertion: base64.StdEncoding.EncodeToString(obj), ClientData: base64.StdEncoding.EncodeToString([]byte(nonce))}
	if av := v.Verify(context.Background(), bad, nonce); av.Reason != aaReasonBadSignature {
		t.Fatalf("expected bad_signature, got %+v", av)
	}
	// The genuine assertion at the same counter still passes (no DoS burn).
	good := Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Assertion: f.assertion(t, nonce, 2), ClientData: base64.StdEncoding.EncodeToString([]byte(nonce))}
	if av := v.Verify(context.Background(), good, nonce); av.Outcome != AttestOutcomePassed {
		t.Fatalf("genuine assertion should pass after forgery attempt, got %+v", av)
	}
}

// ---------------------------------------------------------------------------
// Engine policy tests (mode off/report/require on the verify path)
// ---------------------------------------------------------------------------

func TestEngineAttestOffZeroBehaviourChange(t *testing.T) {
	e := New(0)
	// A verifier in AttestOff must be completely inert, even when the
	// client presents garbage.
	e.SetAttestation(NewAttestVerifier(AttestConfig{Mode: AttestOff}))
	c, err := e.IssueForAction("t1", "sess-off", ActionTypeWithdrawal, "micropension:rsa-1")
	if err != nil {
		t.Fatal(err)
	}
	v, ch, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce,
		passResults(c.Actions, 0.9), &Attestation{Provider: "play_integrity", Token: "garbage"})
	if err != nil || !v.Passed {
		t.Fatalf("off mode must not interfere: v=%+v err=%v", v, err)
	}
	if ch.Attestation != nil {
		t.Fatalf("off mode must record nothing, got %+v", ch.Attestation)
	}
}

func TestEngineRequirePairedNeedsAttestation(t *testing.T) {
	f := newAppleFixture(t)
	e := New(0)
	cfg := f.config(AttestRequire)
	e.SetAttestation(NewAttestVerifier(cfg))

	// Paired (high-assurance) challenge: no attestation -> fail closed.
	c, err := e.IssueForAction("t1", "sess-req", ActionTypeWithdrawal, "micropension:rsa-1")
	if err != nil {
		t.Fatal(err)
	}
	_, ch, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce, passResults(c.Actions, 0.9), nil)
	if !errors.Is(err, ErrAttestationRequired) {
		t.Fatalf("expected ErrAttestationRequired, got %v", err)
	}
	if ch.Attestation == nil || ch.Attestation.Outcome != AttestOutcomeAbsent {
		t.Fatalf("absent verdict should be recorded, got %+v", ch.Attestation)
	}
	// The challenge was consumed (fail-closed, no partial probing).
	if _, _, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce, passResults(c.Actions, 0.9), nil); !errors.Is(err, ErrChallengeUsed) {
		t.Fatalf("challenge must be consumed, got %v", err)
	}

	// Same ceremony WITH a valid attestation passes.
	c2, err := e.IssueForAction("t1", "sess-req", ActionTypeWithdrawal, "micropension:rsa-1")
	if err != nil {
		t.Fatal(err)
	}
	att := &Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, []byte("receipt"))}
	v, ch2, err := e.RespondDetailedAttested(context.Background(), c2.ID, c2.Nonce, passResults(c2.Actions, 0.9), att)
	if err != nil || !v.Passed {
		t.Fatalf("valid attestation should pass: v=%+v err=%v", v, err)
	}
	if ch2.Attestation == nil || ch2.Attestation.Outcome != AttestOutcomePassed {
		t.Fatalf("passed verdict should be recorded, got %+v", ch2.Attestation)
	}

	// Unpaired challenge: require does not bite (report semantics) by default.
	c3, err := e.Issue("sess-plain")
	if err != nil {
		t.Fatal(err)
	}
	v, ch3, err := e.RespondDetailedAttested(context.Background(), c3.ID, c3.Nonce, passResults(c3.Actions, 0.9), nil)
	if err != nil || !v.Passed {
		t.Fatalf("unpaired challenge should pass without attestation: v=%+v err=%v", v, err)
	}
	if ch3.Attestation == nil || ch3.Attestation.Outcome != AttestOutcomeAbsent {
		t.Fatalf("absent verdict should be recorded for unpaired too, got %+v", ch3.Attestation)
	}
}

func TestEngineRequireAllAlsoGatesUnpaired(t *testing.T) {
	f := newAppleFixture(t)
	cfg := f.config(AttestRequire)
	cfg.RequireAll = true
	e := New(0)
	e.SetAttestation(NewAttestVerifier(cfg))
	c, err := e.Issue("sess-ra")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce, passResults(c.Actions, 0.9), nil); !errors.Is(err, ErrAttestationRequired) {
		t.Fatalf("ATTEST_REQUIRE_ALL should gate unpaired challenges too, got %v", err)
	}
}

func TestEngineReportModeRecordsFailure(t *testing.T) {
	f := newAppleFixture(t)
	e := New(0)
	e.SetAttestation(NewAttestVerifier(f.config(AttestReport)))
	c, err := e.IssueForAction("t1", "sess-rep", ActionTypeWithdrawal, "micropension:rsa-1")
	if err != nil {
		t.Fatal(err)
	}
	// Report mode: a failing attestation never blocks the verdict, but the
	// coarse failure is recorded on the challenge.
	bad := &Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, nil)} // receipt missing
	v, ch, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce, passResults(c.Actions, 0.9), bad)
	if err != nil || !v.Passed {
		t.Fatalf("report mode must not block: v=%+v err=%v", v, err)
	}
	if ch.Attestation == nil || ch.Attestation.Outcome != AttestOutcomeFailed || ch.Attestation.Reason != aaReasonReceiptMissing {
		t.Fatalf("failed verdict should be recorded, got %+v", ch.Attestation)
	}
}

func TestEngineRequireModeAttestationFailed(t *testing.T) {
	f := newAppleFixture(t)
	e := New(0)
	e.SetAttestation(NewAttestVerifier(f.config(AttestRequire)))
	c, err := e.IssueForAction("t1", "sess-rf", ActionTypeWithdrawal, "micropension:rsa-1")
	if err != nil {
		t.Fatal(err)
	}
	bad := &Attestation{Provider: AttestProviderAppAttest, KeyID: f.keyID,
		Object: f.attestationObject(t, 1, nil)}
	if _, ch, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce, passResults(c.Actions, 0.9), bad); !errors.Is(err, ErrAttestationFailed) {
		t.Fatalf("expected ErrAttestationFailed, got %v (verdict %+v)", err, ch.Attestation)
	}
}

func TestEngineRequireModeUnconfigured(t *testing.T) {
	e := New(0)
	// Require mode with NO provider configured: fail closed 503.
	e.SetAttestation(NewAttestVerifier(AttestConfig{Mode: AttestRequire, Skew: time.Minute}))
	c, err := e.IssueForAction("t1", "sess-uc", ActionTypeWithdrawal, "micropension:rsa-1")
	if err != nil {
		t.Fatal(err)
	}
	att := &Attestation{Provider: AttestProviderPlayIntegrity, Token: "a.b.c"}
	if _, _, err := e.RespondDetailedAttested(context.Background(), c.ID, c.Nonce, passResults(c.Actions, 0.9), att); !errors.Is(err, ErrAttestationUnconfigured) {
		t.Fatalf("expected ErrAttestationUnconfigured, got %v", err)
	}
}

// TestAttestRestoreNilSafe: restore/sink wiring is a no-op when the seam is
// off or no Apple verifier exists.
func TestAttestRestoreNilSafe(t *testing.T) {
	e := New(0)
	if err := e.RestoreAttestation(nil); err != nil {
		t.Fatal(err)
	}
	e.AttachAttestationSink(persisttest.New())
	var v *Verifier
	if err := v.Restore([]persist.Snapshot{}); err != nil {
		t.Fatal(err)
	}
	v.AttachSink(nil)
}

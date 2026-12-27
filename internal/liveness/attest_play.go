// attest_play.go — Google Play Integrity verdict verification.
//
// The Play Integrity API returns a signed JWT (RS256) whose claims carry
// the device/app/account verdicts. Verification here:
//
//  1. header alg MUST be RS256; the kid is resolved against Google's public
//     JWKS (DefaultPlayJWKSURL) through jwksCache — a TTL-cached,
//     single-flight fetcher with kid-rotation refresh and a negative cache
//     (same discipline as internal/keycloak's package-private client).
//  2. RS256 signature over header.payload.
//  3. exp / iat within the configured clock skew (ATTEST_STRICT_CLOCK_SKEW).
//  4. aud contains the configured package name (PLAY_INTEGRITY_PACKAGE) and,
//     when present, requestDetails.requestPackageName matches it too.
//  5. requestDetails.nonce base64-decodes to exactly the liveness challenge
//     nonce (constant-time compare) — this binds the verdict to THIS
//     challenge, defeating verdict replay across sessions.
//  6. appIntegrity.appRecognitionVerdict == PLAY_RECOGNIZED and
//     deviceIntegrity.deviceRecognitionVerdict contains
//     MEETS_DEVICE_INTEGRITY. accountDetails.appLicensingVerdict is checked
//     only when PLAY_INTEGRITY_REQUIRE_LICENSED=true (optional per policy).
//
// Every failure yields a coarse reason code; the raw JWT is never stored
// or logged.
package liveness

import (
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Coarse Play Integrity failure reasons (AttestVerdict.Reason).
const (
	piReasonMalformed       = "malformed_token"
	piReasonBadAlg          = "bad_alg"
	piReasonUnknownKey      = "unknown_signing_key"
	piReasonBadSignature    = "bad_signature"
	piReasonExpired         = "token_expired"
	piReasonFuture          = "issued_in_future"
	piReasonAudMismatch     = "audience_mismatch"
	piReasonPackageMismatch = "package_mismatch"
	piReasonNonceMismatch   = "nonce_mismatch"
	piReasonAppUnrecognized = "app_not_recognized"
	piReasonDeviceIntegrity = "device_integrity_unmet"
	piReasonLicensing       = "licensing_verdict"
	piReasonKeyFetchFailed  = "key_fetch_failed"
)

// playClaims is the Play Integrity verdict claim set consumed here. The
// verdict payload is nested; standard exp/iat/aud ride alongside. aud may
// be a string or an array (both are legal).
type playClaims struct {
	Exp int64 `json:"exp"`
	Iat int64 `json:"iat"`
	Aud any   `json:"aud"`

	RequestDetails struct {
		RequestPackageName string `json:"requestPackageName"`
		Nonce              string `json:"nonce"`
		TimestampMillis    int64  `json:"timestampMillis"`
	} `json:"requestDetails"`
	AppIntegrity struct {
		AppRecognitionVerdict string `json:"appRecognitionVerdict"`
		PackageName           string `json:"packageName"`
	} `json:"appIntegrity"`
	DeviceIntegrity struct {
		DeviceRecognitionVerdict []string `json:"deviceRecognitionVerdict"`
	} `json:"deviceIntegrity"`
	AccountDetails struct {
		AppLicensingVerdict string `json:"appLicensingVerdict"`
	} `json:"accountDetails"`
}

func (c playClaims) hasAudience(want string) bool {
	switch aud := c.Aud.(type) {
	case string:
		return aud == want
	case []any:
		for _, a := range aud {
			if s, ok := a.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

// playVerifier verifies Play Integrity verdict JWTs.
type playVerifier struct {
	cfg  AttestConfig
	jwks *jwksCache
	now  func() time.Time
}

func newPlayVerifier(cfg AttestConfig, now func() time.Time) *playVerifier {
	url := cfg.PlayJWKSURL
	if url == "" {
		url = DefaultPlayJWKSURL
	}
	return &playVerifier{
		cfg:  cfg,
		jwks: newJWKSCache(url, playJWKSRefreshTTL, playJWKSNegativeTTL, now),
		now:  now,
	}
}

// fail builds a coarse failed verdict.
func (v *playVerifier) fail(reason string, at time.Time) AttestVerdict {
	return AttestVerdict{Provider: AttestProviderPlayIntegrity, Outcome: AttestOutcomeFailed, Reason: reason, At: at}
}

func (v *playVerifier) verify(ctx context.Context, token, nonce string, at time.Time) AttestVerdict {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return v.fail(piReasonMalformed, at)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeJWTSegment(parts[0], &hdr); err != nil {
		return v.fail(piReasonMalformed, at)
	}
	if hdr.Alg != "RS256" {
		return v.fail(piReasonBadAlg, at)
	}
	key, err := v.jwks.keyFor(ctx, hdr.Kid)
	if err != nil {
		if errors.Is(err, errJWKSKidUnknown) {
			return v.fail(piReasonUnknownKey, at)
		}
		return v.fail(piReasonKeyFetchFailed, at)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return v.fail(piReasonMalformed, at)
	}
	if verifyRS256(key, parts[0]+"."+parts[1], sig) != nil {
		return v.fail(piReasonBadSignature, at)
	}
	var claims playClaims
	if err := decodeJWTSegment(parts[1], &claims); err != nil {
		return v.fail(piReasonMalformed, at)
	}
	return v.checkClaims(claims, nonce, at)
}

// checkClaims enforces the verdict payload semantics (split out for
// hermetic unit tests).
func (v *playVerifier) checkClaims(c playClaims, nonce string, at time.Time) AttestVerdict {
	skew := v.cfg.Skew
	if c.Exp == 0 || at.After(time.Unix(c.Exp, 0).Add(skew)) {
		return v.fail(piReasonExpired, at)
	}
	if c.Iat == 0 || time.Unix(c.Iat, 0).After(at.Add(skew)) {
		return v.fail(piReasonFuture, at)
	}
	if v.cfg.PlayPackage == "" {
		return AttestVerdict{Provider: AttestProviderPlayIntegrity, Outcome: AttestOutcomeUnconfigured, Reason: "play_integrity_unconfigured", At: at}
	}
	if !c.hasAudience(v.cfg.PlayPackage) {
		return v.fail(piReasonAudMismatch, at)
	}
	// The verdict's own package claim (when present) must agree with aud.
	if pkg := c.RequestDetails.RequestPackageName; pkg != "" && pkg != v.cfg.PlayPackage {
		return v.fail(piReasonPackageMismatch, at)
	}
	// Nonce binding: the client base64-encodes the liveness challenge nonce
	// when requesting the integrity token; any mismatch means the verdict
	// was minted for a different ceremony (replay).
	gotNonce, err := b64DecodeLoose(c.RequestDetails.Nonce)
	if err != nil || subtle.ConstantTimeCompare(gotNonce, []byte(nonce)) != 1 {
		return v.fail(piReasonNonceMismatch, at)
	}
	if c.AppIntegrity.AppRecognitionVerdict != "PLAY_RECOGNIZED" {
		return v.fail(piReasonAppUnrecognized, at)
	}
	meets := false
	for _, d := range c.DeviceIntegrity.DeviceRecognitionVerdict {
		if d == "MEETS_DEVICE_INTEGRITY" {
			meets = true
			break
		}
	}
	if !meets {
		return v.fail(piReasonDeviceIntegrity, at)
	}
	if v.cfg.PlayRequireLicensed {
		if lv := c.AccountDetails.AppLicensingVerdict; lv != "" && lv != "LICENSED" {
			return v.fail(piReasonLicensing, at)
		}
	}
	return AttestVerdict{Provider: AttestProviderPlayIntegrity, Outcome: AttestOutcomePassed, At: at}
}

// ---------------------------------------------------------------------------
// JWKS cache (same discipline as internal/keycloak's package-private client:
// TTL cache, kid-rotation refresh, single-flight in-flight dedupe, negative
// cache — fail closed on fetch errors).
// ---------------------------------------------------------------------------

const (
	playJWKSRefreshTTL  = time.Hour        // positive-cache TTL
	playJWKSNegativeTTL = 30 * time.Second // failure suppression window
)

var errJWKSKidUnknown = errors.New("liveness: unknown signing key (kid)")

// jwksCache is a minimal caching, single-flight JWKS fetcher for RSA
// signing keys. It mirrors internal/keycloak/jwks.go; that client is
// package-private and Config-coupled, so a local equivalent lives here.
type jwksCache struct {
	url     string
	refresh time.Duration
	negTTL  time.Duration
	now     func() time.Time
	httpDo  func(ctx context.Context, url string) ([]byte, int, error)

	mu       sync.Mutex
	keys     map[string]*rsa.PublicKey
	fetched  time.Time
	failedAt time.Time
	inflight chan struct{}
	lastErr  error
}

func newJWKSCache(url string, refresh, negTTL time.Duration, now func() time.Time) *jwksCache {
	return &jwksCache{
		url:     url,
		refresh: refresh,
		negTTL:  negTTL,
		now:     now,
		httpDo:  httpGetLimited,
	}
}

// httpGetLimited performs a bounded GET and returns (body, status).
func httpGetLimited(ctx context.Context, url string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// keyFor returns the RSA public key for kid, refreshing the cache on TTL
// expiry or on an unknown kid (rotation). Fetch failures fail closed.
func (c *jwksCache) keyFor(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if kid == "" {
		return nil, errJWKSKidUnknown
	}
	c.mu.Lock()
	if k, ok := c.keys[kid]; ok && c.now().Sub(c.fetched) < c.refresh {
		c.mu.Unlock()
		return k, nil
	}
	c.mu.Unlock()
	// Stale cache, cold start, or unknown kid: single-flight refresh.
	if err := c.refreshKeys(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return nil, errJWKSKidUnknown
}

// refreshKeys fetches the JWKS document, deduping concurrent refreshes:
// concurrent callers block on the in-flight result instead of stampeding
// the endpoint. Failures are negative-cached for negTTL.
func (c *jwksCache) refreshKeys(ctx context.Context) error {
	c.mu.Lock()
	if c.inflight != nil {
		wait := c.inflight
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		c.mu.Lock()
		err := c.lastErr
		c.mu.Unlock()
		return err
	}
	// Negative cache: a recent failure suppresses immediate refetches.
	if !c.failedAt.IsZero() && c.now().Sub(c.failedAt) < c.negTTL {
		c.mu.Unlock()
		return errors.New("liveness: JWKS fetch suppressed (recent failure)")
	}
	ch := make(chan struct{})
	c.inflight = ch
	c.mu.Unlock()

	keys, err := c.fetch(ctx)

	c.mu.Lock()
	c.inflight = nil
	c.lastErr = err
	if err != nil {
		c.failedAt = c.now()
	} else {
		c.keys = keys
		c.fetched = c.now()
		c.failedAt = time.Time{}
	}
	c.mu.Unlock()
	close(ch)
	return err
}

type jwksJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (j jwksJWK) rsaKey() (*rsa.PublicKey, error) {
	if j.Kty != "RSA" || j.N == "" || j.E == "" {
		return nil, fmt.Errorf("liveness: unsupported JWK (kty=%q)", j.Kty)
	}
	nb, err := base64.RawURLEncoding.DecodeString(j.N)
	if err != nil {
		return nil, fmt.Errorf("liveness: bad JWK modulus: %w", err)
	}
	eb, err := base64.RawURLEncoding.DecodeString(j.E)
	if err != nil {
		return nil, fmt.Errorf("liveness: bad JWK exponent: %w", err)
	}
	eInt := 0
	for _, b := range eb {
		eInt = eInt<<8 | int(b)
	}
	if eInt == 0 {
		return nil, errors.New("liveness: zero JWK exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eInt}, nil
}

func (c *jwksCache) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	body, status, err := c.httpDo(ctx, c.url)
	if err != nil {
		return nil, fmt.Errorf("liveness: JWKS fetch: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("liveness: JWKS fetch: status %d", status)
	}
	var doc struct {
		Keys []jwksJWK `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("liveness: JWKS parse: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, j := range doc.Keys {
		k, err := j.rsaKey()
		if err != nil {
			continue // skip non-RSA / malformed keys; others may verify
		}
		keys[j.Kid] = k
	}
	if len(keys) == 0 {
		return nil, errors.New("liveness: JWKS contains no usable RSA keys")
	}
	return keys, nil
}

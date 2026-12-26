// JWKS client: fetches the realm signing keys from
// {issuer}/protocol/openid-connect/certs with a TTL cache, kid-rotation
// refresh, single-flight in-flight dedupe, and a negative cache that
// suppresses fetch storms against a down Keycloak (fail-closed deny).
package keycloak

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync"
	"time"
)

// ErrKeyNotFound means the token's kid is absent from the realm JWKS
// even after a refresh — the token is denied.
var ErrKeyNotFound = errors.New("keycloak: unknown signing key (kid)")

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type jwksDoc struct {
	Keys []jwk `json:"keys"`
}

// rsaKey parses an RSA JWK (base64url modulus/exponent).
func (j jwk) rsaKey() (*rsa.PublicKey, error) {
	if j.Kty != "RSA" || j.N == "" || j.E == "" {
		return nil, fmt.Errorf("keycloak: unsupported JWK (kty=%q)", j.Kty)
	}
	nb, err := base64.RawURLEncoding.DecodeString(j.N)
	if err != nil {
		return nil, fmt.Errorf("keycloak: bad JWK modulus: %w", err)
	}
	eb, err := base64.RawURLEncoding.DecodeString(j.E)
	if err != nil {
		return nil, fmt.Errorf("keycloak: bad JWK exponent: %w", err)
	}
	e := 0
	for _, b := range eb {
		e = e<<8 | int(b)
	}
	if e == 0 {
		return nil, errors.New("keycloak: zero JWK exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}, nil
}

// jwksClient is a caching, single-flight JWKS fetcher.
type jwksClient struct {
	url     string
	http    *http.Client
	refresh time.Duration // positive-cache TTL
	negTTL  time.Duration // failure suppression window
	now     func() time.Time

	mu       sync.Mutex
	keys     map[string]*rsa.PublicKey
	fetched  time.Time     // last successful fetch (zero = never)
	failedAt time.Time     // last failed fetch (negative cache)
	inflight chan struct{} // non-nil while a fetch is in progress (closed on completion)
	lastErr  error         // result of the last completed fetch (for waiters)
}

func newJWKSClient(cfg Config) *jwksClient {
	return &jwksClient{
		url:     cfg.jwksURL(),
		http:    &http.Client{Timeout: 5 * time.Second},
		refresh: cfg.refreshTTL(),
		negTTL:  cfg.negativeTTL(),
		now:     time.Now,
	}
}

// keyFor returns the RSA public key for kid, refreshing the cache on TTL
// expiry or on an unknown kid (rotation). Fetch failures fail closed.
func (c *jwksClient) keyFor(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if kid == "" {
		return nil, ErrKeyNotFound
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
	return nil, ErrKeyNotFound
}

// refreshKeys fetches the JWKS document, deduping concurrent refreshes:
// concurrent callers block on the in-flight result instead of stampeding
// the realm endpoint. Failures are negative-cached for negTTL.
func (c *jwksClient) refreshKeys(ctx context.Context) error {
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
		err := errors.New("keycloak: JWKS fetch suppressed (recent failure)")
		c.mu.Unlock()
		return err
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

func (c *jwksClient) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("keycloak: JWKS fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("keycloak: JWKS fetch: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("keycloak: JWKS read: %w", err)
	}
	var doc jwksDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("keycloak: JWKS parse: %w", err)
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
		return nil, errors.New("keycloak: JWKS contains no usable RSA keys")
	}
	return keys, nil
}

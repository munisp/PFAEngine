// Package permify integrates Permify (Google-Zanzibar-style authz) as the
// policy plane for STAFF authorization (Wave: Permify adoption).
//
// Design notes:
//   - Zero-dependency REST client against the Permify v1 HTTP API
//     (net/http + encoding/json only — same zero-dep discipline as
//     internal/falkor).
//   - NewFromEnv is env-gated (PERMIFY_URL); unset returns a NoopClient
//     whose calls fail with ErrNotConfigured so callers fall back to the
//     in-process RBAC — the same fail-soft pattern as the Kafka bus
//     fallback in internal/stream. BUT money-moving/approval endpoint
//     classes are fail-CLOSED: when Permify IS configured and
//     unreachable, ApprovalGate decisions deny (see authorizer.go).
//   - Checks are cached in-process with a short TTL (default 10s, env
//     PERMIFY_CACHE_TTL; "0" disables the cache) bounding revocation
//     latency; relationship writes/deletes Invalidate the cache
//     immediately. Cache hits/misses are counted (Client.CacheStats).
//   - Every request honors the caller's context; a 500ms default client
//     timeout (env PERMIFY_TIMEOUT) is the backstop so a wedged Permify
//     can never hang a request path.
package permify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNotConfigured is returned by NoopClient for every call: Permify is
// not configured (PERMIFY_URL unset) and the caller must fall back to
// in-process RBAC.
var ErrNotConfigured = errors.New("permify: PERMIFY_URL not configured")

// Defaults (env-tunable; malformed values fail closed to these with a
// logged warning — never panic on operator typos). The 10s cache default
// (Wave 31, down from 30s) tightens the revocation SLA while still
// absorbing the per-request check amplification on hot staff routes; the
// documented worst-case envelope stays ≤30s when operators raise it.
const (
	defaultTimeout  = 500 * time.Millisecond // PERMIFY_TIMEOUT
	defaultCacheTTL = 10 * time.Second       // PERMIFY_CACHE_TTL ("0" disables)
)

// EntityRef identifies a Permify entity ("benefit_claim:clm-123").
type EntityRef struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// SubjectRef identifies a Permify subject ("user:ada@pfa.ng", optional
// relation e.g. "member" for subject sets).
type SubjectRef struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Relation string `json:"relation,omitempty"`
}

// Tuple is one relationship: Entity#Relation@Subject.
type Tuple struct {
	Entity   EntityRef  `json:"entity"`
	Relation string     `json:"relation"`
	Subject  SubjectRef `json:"subject"`
}

// CheckRequest is one permission check. Context carries optional ABAC
// attributes declared in the schema; keys must match schema attribute
// names. (Maker-checker is modelled relationally — ent#creator@user —
// because Permify's DSL has no attribute negation; see schema.perm.)
type CheckRequest struct {
	Tenant     string
	Entity     EntityRef
	Permission string
	Subject    SubjectRef
	Context    map[string]any
}

// Checker is the client surface the Authorizer and seeding depend on.
// *Client is the production implementation; NoopClient the env-off one.
type Checker interface {
	Check(ctx context.Context, req CheckRequest) (bool, error)
	WriteRelationship(ctx context.Context, tenant string, t Tuple) error
	DeleteRelationship(ctx context.Context, tenant string, t Tuple) error
	SchemaWrite(ctx context.Context, tenant, schema string) (string, error)
}

// Client is the zero-dependency Permify v1 REST client.
type Client struct {
	base    string
	hc      *http.Client
	timeout time.Duration
	cache   *ttlCache
}

// Option customises a Client (tests; production uses NewFromEnv).
type Option func(*Client)

// WithHTTPClient overrides the HTTP client (tests).
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// New builds a client for baseURL ("http://permify:3476") with the env
// defaults (or the package defaults when the env is unset/malformed).
func New(baseURL string, opts ...Option) *Client {
	c := &Client{
		base:    strings.TrimRight(baseURL, "/"),
		timeout: envDuration("PERMIFY_TIMEOUT", defaultTimeout),
		cache:   newTTLCache(envTTL("PERMIFY_CACHE_TTL", defaultCacheTTL)),
		hc:      &http.Client{},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// NewFromEnv returns the production Checker: a real client when
// PERMIFY_URL is set, NoopClient otherwise.
func NewFromEnv() Checker {
	u := strings.TrimSpace(os.Getenv("PERMIFY_URL"))
	if u == "" {
		return NoopClient{}
	}
	return New(u)
}

// envDuration parses an env var as a Go duration ("500ms") or, failing
// that, as plain milliseconds ("500"). Unset/malformed/non-positive
// values fail closed to def with a logged warning.
func envDuration(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	log.Printf("[permify] %s=%q invalid (want duration e.g. 500ms); using default %s", name, raw, def)
	return def
}

// envTTL parses a TTL env var like envDuration but additionally honours
// an explicit zero ("0", "0s") as DISABLE the cache — the documented
// PERMIFY_CACHE_TTL=0 escape hatch for revocation-sensitive rollouts.
// Negatives and malformed values still fail closed to def.
func envTTL(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d < 0 {
			log.Printf("[permify] %s=%q invalid (negative); using default %s", name, raw, def)
			return def
		}
		return d // zero allowed: cache disabled
	}
	if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
		return time.Duration(ms) * time.Millisecond
	}
	log.Printf("[permify] %s=%q invalid (want duration e.g. 10s, or 0 to disable); using default %s", name, raw, def)
	return def
}

// --- Permify v1 REST shapes -------------------------------------------------

type checkBody struct {
	Metadata   metadata      `json:"metadata"`
	Entity     EntityRef     `json:"entity"`
	Permission string        `json:"permission"`
	Subject    SubjectRef    `json:"subject"`
	Context    *checkContext `json:"context,omitempty"`
}

type metadata struct {
	SchemaVersion string `json:"schema_version"`
	SnapToken     string `json:"snap_token"`
	Depth         int    `json:"depth"`
}

type checkContext struct {
	Data map[string]any `json:"data,omitempty"`
}

// Check answers "may Subject do Permission on Entity in Tenant?"
// Allowed results are cached for the TTL; denials are NOT cached so a
// just-granted relationship takes effect on the next check.
func (c *Client) Check(ctx context.Context, req CheckRequest) (bool, error) {
	key := cacheKey(req)
	if allowed, ok := c.cache.get(key); ok {
		return allowed, nil
	}
	body := checkBody{
		Metadata:   metadata{Depth: 20},
		Entity:     req.Entity,
		Permission: req.Permission,
		Subject:    req.Subject,
	}
	if len(req.Context) > 0 {
		body.Context = &checkContext{Data: req.Context}
	}
	var resp struct {
		Can json.RawMessage `json:"can"`
	}
	if err := c.post(ctx, "/v1/tenants/"+req.Tenant+"/permissions/check", body, &resp); err != nil {
		return false, err
	}
	allowed, err := parseCheckResult(resp.Can)
	if err != nil {
		return false, err
	}
	if allowed {
		c.cache.set(key, true)
	}
	return allowed, nil
}

// parseCheckResult accepts both Permify wire forms: the protojson enum
// string ("CHECK_RESULT_ALLOWED") and the legacy numeric (1).
func parseCheckResult(raw json.RawMessage) (bool, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s == "CHECK_RESULT_ALLOWED", nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n == 1, nil
	}
	return false, fmt.Errorf("permify: unrecognised check result %s", raw)
}

// WriteRelationship creates one tuple (idempotent server-side via the
// returned snap token) and invalidates the decision cache — grants must
// be visible immediately, revocations within the cache TTL at worst.
func (c *Client) WriteRelationship(ctx context.Context, tenant string, t Tuple) error {
	err := c.post(ctx, "/v1/tenants/"+tenant+"/relationships/write",
		map[string]any{"metadata": metadata{Depth: 20}, "tuples": []Tuple{t}}, nil)
	c.cache.invalidate()
	return err
}

// DeleteRelationship removes matching tuples (subject-scoped filter)
// and invalidates the decision cache.
func (c *Client) DeleteRelationship(ctx context.Context, tenant string, t Tuple) error {
	filter := map[string]any{
		"entity":   map[string]any{"type": t.Entity.Type, "ids": []string{t.Entity.ID}},
		"relation": t.Relation,
	}
	if t.Subject.ID != "" {
		ids := []string{t.Subject.ID}
		filter["subject"] = map[string]any{"type": t.Subject.Type, "ids": ids, "relation": t.Subject.Relation}
	}
	err := c.post(ctx, "/v1/tenants/"+tenant+"/relationships/delete",
		map[string]any{"filter": filter}, nil)
	c.cache.invalidate()
	return err
}

// SchemaWrite installs the authorization model and returns the new
// schema version. Schemas are immutable server-side; each write creates
// a version — safe to re-run at bootstrap (idempotent content).
func (c *Client) SchemaWrite(ctx context.Context, tenant, schema string) (string, error) {
	var resp struct {
		SchemaVersion string `json:"schema_version"`
	}
	err := c.post(ctx, "/v1/tenants/"+tenant+"/schemas/write",
		map[string]any{"schema": schema}, &resp)
	return resp.SchemaVersion, err
}

// post issues one JSON POST and decodes the response. Non-2xx is an
// error carrying the status and a bounded body snippet — the caller's
// failure policy (fail-open read / fail-closed money) lives in the
// Authorizer, not here.
func (c *Client) post(ctx context.Context, path string, body, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("permify %s: %w", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("permify %s: read: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := string(data)
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return fmt.Errorf("permify %s: status %d: %s", path, resp.StatusCode, snippet)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("permify %s: decode: %w", path, err)
		}
	}
	return nil
}

// --- TTL decision cache ------------------------------------------------------

// ttlCache is the short-TTL in-process decision cache. Only allows are
// stored (denials never cached — a fresh grant must take effect on the
// very next check). A zero ttl disables the cache: get always misses and
// set is a no-op. Hits and misses are counted for Client.CacheStats.
type ttlCache struct {
	mu     sync.Mutex
	ttl    time.Duration
	allows map[string]time.Time // cacheKey -> expiry (only allows cached)
	hits   int64
	misses int64
}

func newTTLCache(ttl time.Duration) *ttlCache {
	return &ttlCache{ttl: ttl, allows: map[string]time.Time{}}
}

func cacheKey(r CheckRequest) string {
	// Context attributes participate in the key: two requests differing
	// only in ABAC context must never share a cache entry. (The client
	// never sends Permify snap tokens — checks run at "latest" — so no
	// snap token participates in the key; the TTL bounds staleness.)
	var b strings.Builder
	b.WriteString(r.Tenant)
	b.WriteByte('|')
	b.WriteString(r.Entity.Type)
	b.WriteByte(':')
	b.WriteString(r.Entity.ID)
	b.WriteByte('|')
	b.WriteString(r.Permission)
	b.WriteByte('|')
	b.WriteString(r.Subject.Type)
	b.WriteByte(':')
	b.WriteString(r.Subject.ID)
	if len(r.Context) > 0 {
		j, _ := json.Marshal(r.Context) // deterministic for maps with string keys in encoding/json
		b.WriteByte('|')
		b.Write(j)
	}
	return b.String()
}

func (c *ttlCache) get(key string) (bool, bool) {
	if c.ttl <= 0 {
		return false, false // disabled: every check reaches Permify
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.allows[key]
	if !ok {
		c.misses++
		return false, false
	}
	if time.Now().After(exp) {
		delete(c.allows, key)
		c.misses++
		return false, false
	}
	c.hits++
	return true, true
}

func (c *ttlCache) set(key string, allowed bool) {
	if !allowed || c.ttl <= 0 {
		return // denials never cached: a new grant must take effect next check
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allows[key] = time.Now().Add(c.ttl)
}

// stats returns cumulative cache hits/misses (monotonic since process
// start). Only lookups on an enabled cache are counted — a disabled
// cache reports (0, 0), honestly "no caching in effect".
func (c *ttlCache) stats() (hits, misses int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// CacheStats returns cumulative allow-cache hits/misses since process
// start — the cheapest health signal for the decision cache (a healthy
// deployment on hot staff routes should show a high hit ratio; a sudden
// drop to zero hits with climbing misses means the cache was disabled,
// the TTL collapsed, or invalidations are churning). Counters are
// process-local like the cache itself; surface them via your metrics
// scraping of the host service.
func (c *Client) CacheStats() (hits, misses int64) {
	return c.cache.stats()
}

// invalidate flushes all cached decisions (grants and revocations
// visible immediately; bounded worst case is the TTL).
func (c *ttlCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allows = map[string]time.Time{}
}

// --- NoopClient ---------------------------------------------------------------

// NoopClient is returned by NewFromEnv when PERMIFY_URL is unset. Every
// call fails with ErrNotConfigured so the Authorizer falls back to
// in-process RBAC — same fail-soft pattern as the Kafka bus fallback.
type NoopClient struct{}

func (NoopClient) Check(context.Context, CheckRequest) (bool, error) {
	return false, ErrNotConfigured
}
func (NoopClient) WriteRelationship(context.Context, string, Tuple) error {
	return ErrNotConfigured
}
func (NoopClient) DeleteRelationship(context.Context, string, Tuple) error {
	return ErrNotConfigured
}
func (NoopClient) SchemaWrite(context.Context, string, string) (string, error) {
	return "", ErrNotConfigured
}

// Package dapr integrates the OPTIONAL Dapr sidecar (Wave 24, user
// directive; see docs/DAPR.md) for service invocation and pub/sub.
//
// Design notes (same zero-dependency, fail-soft discipline as
// internal/permify and internal/keycloak):
//
//   - Zero new go.mod dependencies: the sidecar is driven over its HTTP
//     API (net/http + encoding/json only).
//   - ConfigFromEnv is env-gated (DAPR_HTTP_PORT). When the sidecar port
//     is unset the package returns the NoopClient, whose calls fail with
//     ErrNotConfigured so every caller keeps the pre-existing direct
//     path as primary. Direct wiring remains the fallback even when the
//     sidecar IS configured but unreachable (Invoke transport errors);
//     only application-level (non-2xx) responses are authoritative.
//   - Fail-soft everywhere: Invoke transport errors are returned so the
//     caller falls back to direct HTTP with a loud log; Publish errors
//     are logged and swallowed by BusAdapter exactly like the Kafka
//     BusAdapter in internal/stream — an event sink outage must never
//     break an engine's state transition or block a money path.
//   - Bounded time: a 2s default client timeout (env DAPR_TIMEOUT_MS)
//     is the backstop so a wedged sidecar can never hang a request
//     path; one bounded retry fires on connection-refused (sidecar
//     mid-boot), then the caller's direct fallback takes over.
//
// Pub/sub wire format: CloudEvents 1.0 structured mode
// (Content-Type application/cloudevents+json). Structured CloudEvents
// keep the canonical events.Envelope intact under .data so consumers
// (cmd/notification's /dapr/events/* handlers) decode exactly the same
// envelope the Kafka and in-process buses carry — no forked schemas.
// Raw-payload publishing (metadata.rawPayload=true) was rejected for
// the same reason: it would publish only the envelope bytes with the
// routing metadata implicit.
package dapr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

// ErrNotConfigured is returned by NoopClient for every call: the Dapr
// sidecar is not configured (DAPR_HTTP_PORT unset) and the caller must
// use the direct path.
var ErrNotConfigured = errors.New("dapr: DAPR_HTTP_PORT not configured")

// DefaultPubsub is the platform pub/sub component name
// (deploy/dapr/components/pubsub-redis.yaml in dev, pubsub-kafka.yaml
// as the production anchor; same logical name, broker swapped).
const DefaultPubsub = "pfaengine-pubsub"

// Defaults (env-tunable; malformed values fail closed to these with a
// logged warning — never panic on operator typos).
const (
	defaultTimeout   = 2 * time.Second // DAPR_TIMEOUT_MS
	retryBackoff     = 50 * time.Millisecond
	maxResponseBytes = 1 << 20
)

// HTTPError is a non-2xx sidecar/application response: the request
// reached the target app and the app answered, so the caller must NOT
// fall back to the direct path (the answer is authoritative).
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("dapr: sidecar responded %d: %s", e.Status, e.Body)
}

// Config is the sidecar client configuration.
type Config struct {
	// HTTPPort is the sidecar HTTP port (DAPR_HTTP_PORT). Zero disables
	// the client (NoopClient).
	HTTPPort int
	// AppID is this service's Dapr app-id (DAPR_APP_ID); used as the
	// CloudEvent source on Publish.
	AppID string
	// Timeout overrides defaultTimeout (DAPR_TIMEOUT_MS; tests).
	Timeout time.Duration
}

// Enabled reports whether the sidecar client is configured.
func (c Config) Enabled() bool { return c.HTTPPort > 0 }

func (c Config) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return defaultTimeout
}

// ConfigFromEnv builds the sidecar config from the environment:
//
//	DAPR_HTTP_PORT — sidecar HTTP port; UNSET (or malformed) disables
//	                 the client and every caller stays on the direct
//	                 path (same env-gate pattern as PERMIFY_URL).
//	DAPR_APP_ID    — this service's Dapr app-id; optional, used as the
//	                 CloudEvent source attribute on Publish.
//	DAPR_TIMEOUT_MS— per-call timeout in milliseconds (default 2000).
func ConfigFromEnv() Config {
	var cfg Config
	raw := strings.TrimSpace(os.Getenv("DAPR_HTTP_PORT"))
	if raw != "" {
		if p, err := strconv.Atoi(raw); err == nil && p > 0 && p <= 65535 {
			cfg.HTTPPort = p
		} else {
			log.Printf("[dapr] DAPR_HTTP_PORT=%q invalid; sidecar client disabled (direct paths stay primary)", raw)
		}
	}
	cfg.AppID = strings.TrimSpace(os.Getenv("DAPR_APP_ID"))
	if raw := strings.TrimSpace(os.Getenv("DAPR_TIMEOUT_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 && ms <= 60000 {
			cfg.Timeout = time.Duration(ms) * time.Millisecond
		} else {
			log.Printf("[dapr] DAPR_TIMEOUT_MS=%q invalid; using default %s", raw, defaultTimeout)
		}
	}
	return cfg
}

// Sidecar is the client surface callers depend on (fakeable in tests).
type Sidecar interface {
	Invoke(ctx context.Context, appID, method, path string, hdr http.Header, body []byte) ([]byte, error)
	Publish(ctx context.Context, pubsub, topic string, e events.Envelope) error
}

// NoopClient is the disabled-sidecar client (DAPR_HTTP_PORT unset).
type NoopClient struct{}

func (NoopClient) Invoke(context.Context, string, string, string, http.Header, []byte) ([]byte, error) {
	return nil, ErrNotConfigured
}

func (NoopClient) Publish(context.Context, string, string, events.Envelope) error {
	return ErrNotConfigured
}

// Client is the zero-dependency Dapr sidecar HTTP client.
type Client struct {
	base    string
	appID   string
	hc      *http.Client
	timeout time.Duration
}

// NewClient builds a sidecar client for cfg. The sidecar always binds
// the loopback interface of the pod/compose service network.
func NewClient(cfg Config) *Client {
	return &Client{
		base:    fmt.Sprintf("http://127.0.0.1:%d", cfg.HTTPPort),
		appID:   cfg.AppID,
		timeout: cfg.timeout(),
		hc:      &http.Client{Timeout: cfg.timeout()},
	}
}

// NewFromEnv returns the env-configured client: a *Client when
// DAPR_HTTP_PORT is set, NoopClient otherwise.
func NewFromEnv() Sidecar {
	cfg := ConfigFromEnv()
	if !cfg.Enabled() {
		return NoopClient{}
	}
	return NewClient(cfg)
}

// CloudEvent is the structured-mode CloudEvents 1.0 envelope used on
// Publish (see the package doc for the format choice).
type CloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	ID              string          `json:"id"`
	Time            string          `json:"time,omitempty"`
	DataContentType string          `json:"datacontenttype"`
	Data            json.RawMessage `json:"data"`
}

// cloudEvent wraps one canonical events.Envelope as a structured
// CloudEvent. The envelope itself rides under .data unchanged.
func (c *Client) cloudEvent(topic string, e events.Envelope) (CloudEvent, error) {
	src := c.appID
	if src == "" {
		src = "pfaengine"
	}
	data, err := json.Marshal(e)
	if err != nil {
		return CloudEvent{}, err
	}
	return CloudEvent{
		SpecVersion:     "1.0",
		Type:            topic,
		Source:          src,
		ID:              e.ID,
		Time:            e.OccurredAt.UTC().Format(time.RFC3339Nano),
		DataContentType: "application/json",
		Data:            data,
	}, nil
}

// doOnce performs one HTTP request and classifies the response: a
// non-2xx status is an *HTTPError (authoritative application answer),
// a transport error is returned wrapped for retry/fallback decisions.
func (c *Client) doOnce(ctx context.Context, req *http.Request) ([]byte, error) {
	resp, err := c.hc.Do(req.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{Status: resp.StatusCode, Body: truncate(string(data), 300)}
	}
	return data, nil
}

// do issues the request with one bounded retry on connection-refused
// (sidecar still booting). Every other transport error is returned
// immediately so the caller can fall back to the direct path.
func (c *Client) do(ctx context.Context, build func() (*http.Request, error)) ([]byte, error) {
	var he *HTTPError
	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}
		data, err := c.doOnce(ctx, req)
		if err == nil {
			return data, nil
		}
		// Authoritative application answers never retry, never fall back.
		if errors.As(err, &he) {
			return nil, err
		}
		// Retry once only for connection-refused (sidecar mid-boot);
		// anything else is the caller's direct-fallback signal.
		if attempt == 0 && errors.Is(err, syscall.ECONNREFUSED) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryBackoff):
			}
			continue
		}
		return nil, err
	}
}

// Invoke calls a method on another service through the sidecar:
//
//	POST http://127.0.0.1:{port}/v1.0/invoke/{appID}/method/{path}
//
// Transport errors are returned so the caller falls back to the direct
// HTTP path; a non-2xx answer from the target app is returned as
// *HTTPError and is authoritative (no fallback — the app answered).
// hdr carries caller headers (X-Tenant-ID, Authorization) through the
// sidecar so the target's tenant/auth middleware sees the same request
// it would see on the direct path.
func (c *Client) Invoke(ctx context.Context, appID, method, path string, hdr http.Header, body []byte) ([]byte, error) {
	u := fmt.Sprintf("%s/v1.0/invoke/%s/method/%s", c.base,
		url.PathEscape(appID), strings.TrimPrefix(path, "/"))
	return c.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequest(method, u, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, vs := range hdr {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	})
}

// Publish posts one canonical envelope to a pub/sub topic through the
// sidecar:
//
//	POST http://127.0.0.1:{port}/v1.0/publish/{pubsub}/{topic}
//
// with a structured CloudEvents 1.0 body (see package doc). The sidecar
// answers 204 No Content on success; any 2xx is accepted.
func (c *Client) Publish(ctx context.Context, pubsub, topic string, e events.Envelope) error {
	ce, err := c.cloudEvent(topic, e)
	if err != nil {
		return err
	}
	body, err := json.Marshal(ce)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/v1.0/publish/%s/%s", c.base,
		url.PathEscape(pubsub), url.PathEscape(topic))
	_, err = c.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/cloudevents+json")
		return req, nil
	})
	return err
}

// BusAdapter adapts a Sidecar to the events.Publisher shape the engine
// SetBus hooks take (in-process signature, no ctx) — the Dapr twin of
// stream.BusAdapter. Publish failures are logged and swallowed so a
// sidecar/broker outage never breaks an engine's state transition; the
// in-memory engine state remains authoritative and the event log
// replays on recovery.
type BusAdapter struct {
	s      Sidecar
	pubsub string
}

// NewBusAdapter binds s to the named pub/sub component ("" →
// DefaultPubsub).
func NewBusAdapter(s Sidecar, pubsub string) BusAdapter {
	if pubsub == "" {
		pubsub = DefaultPubsub
	}
	return BusAdapter{s: s, pubsub: pubsub}
}

func (a BusAdapter) Publish(e events.Envelope) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.s.Publish(ctx, a.pubsub, e.Topic, e); err != nil && !errors.Is(err, ErrNotConfigured) {
		log.Printf("[dapr] publish %s (id=%s) failed: %v", e.Topic, e.ID, err)
	}
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

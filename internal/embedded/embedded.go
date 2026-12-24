// Package embedded implements the open-pensions developer layer: scoped
// API keys and webhook subscriptions so payroll providers, gig platforms,
// HR tools and banks can embed pension contributions and balance checks
// directly in their products — the distribution moat for the platform.
package embedded

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/webhk"
)

// Scope is an API permission.
type Scope string

const (
	ScopeContribute  Scope = "contributions:write"
	ScopeBalanceRead Scope = "balances:read"
	ScopeEnrol       Scope = "enrolment:write"
	ScopeWebhooks    Scope = "webhooks:manage"
)

var (
	ErrNoKey       = errors.New("embedded: api key not found")
	ErrRevoked     = errors.New("embedded: api key revoked")
	ErrScopeDenied = errors.New("embedded: scope not granted")
	ErrNoWebhook   = errors.New("embedded: webhook not found")
)

// Key is an issued API key. Only the SHA-256 hash is stored.
type Key struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Label     string    `json:"label"` // e.g. "payroll-partner-acme"
	Hash      string    `json:"-"`
	Scopes    []Scope   `json:"scopes"`
	Sandbox   bool      `json:"sandbox"`
	Revoked   bool      `json:"revoked"`
	CreatedAt time.Time `json:"created_at"`
}

// Webhook is an event subscription.
type Webhook struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	URL       string    `json:"url"`
	Events    []string  `json:"events"` // contribution.posted | benefit.approved | ...
	Secret    string    `json:"-"`
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
}

// Delivery is one webhook delivery attempt (audit).
type Delivery struct {
	WebhookID string    `json:"webhook_id"`
	Event     string    `json:"event"`
	Status    int       `json:"status"`
	At        time.Time `json:"at"`
}

// Sender posts a signed payload to a webhook URL and returns the HTTP
// status code (0 on transport failure). The payload is signed with the
// webhook's per-endpoint secret (X-PFA-Signature, HMAC-SHA256).
type Sender func(url string, payload []byte, secret string) (status int, err error)

// NewHTTPSender returns the production sender: one JSON POST with the
// X-PFA-Signature header and a 5s timeout. A nil client uses a default
// timeout client.
func NewHTTPSender(client *http.Client) Sender {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return func(url string, payload []byte, secret string) (int, error) {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(webhk.SignatureHeader, webhk.Sign(secret, payload))
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}
}

// Engine manages keys, webhooks and deliveries.
type Engine struct {
	mu         sync.Mutex
	keys       map[string]*Key // tenantID|id
	webhooks   map[string]*Webhook
	deliveries []Delivery
	seq        int
	sender     Sender
}

func NewEngine() *Engine {
	return &Engine{keys: map[string]*Key{}, webhooks: map[string]*Webhook{}, sender: NewHTTPSender(nil)}
}

// SetSender overrides the webhook transport (tests); nil restores the
// production HTTP sender.
func (e *Engine) SetSender(s Sender) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s == nil {
		s = NewHTTPSender(nil)
	}
	e.sender = s
}

// IssueKey creates a key and returns the plaintext token once — only the
// hash is retained.
func (e *Engine) IssueKey(tenantID, label string, scopes []Scope, sandbox bool, at time.Time) (Key, string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return Key{}, "", err
	}
	token := "pfa_" + hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	k := &Key{ID: fmt.Sprintf("key-%06d", e.seq), TenantID: tenantID, Label: label,
		Hash: hex.EncodeToString(sum[:]), Scopes: scopes, Sandbox: sandbox, CreatedAt: at}
	e.keys[tenantID+"|"+k.ID] = k
	return *k, token, nil
}

// Authorize checks a presented token for a scope.
func (e *Engine) Authorize(tenantID, token string, scope Scope) (Key, error) {
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range e.keys {
		if k.TenantID == tenantID && k.Hash == hash {
			if k.Revoked {
				return Key{}, ErrRevoked
			}
			for _, s := range k.Scopes {
				if s == scope {
					return *k, nil
				}
			}
			return Key{}, ErrScopeDenied
		}
	}
	return Key{}, ErrNoKey
}

// RevokeKey disables a key.
func (e *Engine) RevokeKey(tenantID, keyID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	k, ok := e.keys[tenantID+"|"+keyID]
	if !ok {
		return ErrNoKey
	}
	k.Revoked = true
	return nil
}

// Subscribe registers a webhook.
func (e *Engine) Subscribe(tenantID, url string, events []string, at time.Time) Webhook {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	w := &Webhook{ID: fmt.Sprintf("wh-%06d", e.seq), TenantID: tenantID, URL: url,
		Events: events, Secret: hex.EncodeToString(raw), Active: true, CreatedAt: at}
	e.webhooks[tenantID+"|"+w.ID] = w
	return *w
}

// Dispatch fans an event out to matching active webhooks: each match gets
// a real signed HTTP POST (HMAC-SHA256 over the body with the webhook
// secret) and the delivery log records the actual HTTP status — 0 when the
// endpoint was unreachable. Sends run outside the registry lock so a slow
// endpoint never blocks key/webhook management.
func (e *Engine) Dispatch(tenantID, event string, at time.Time) []Delivery {
	payload, _ := json.Marshal(map[string]any{"event": event, "at": at})
	e.mu.Lock()
	var targets []*Webhook
	for _, w := range e.webhooks {
		if w.TenantID != tenantID || !w.Active {
			continue
		}
		for _, ev := range w.Events {
			if ev == event {
				targets = append(targets, w)
				break
			}
		}
	}
	sender := e.sender
	e.mu.Unlock()

	var out []Delivery
	for _, w := range targets {
		status, err := sender(w.URL, payload, w.Secret)
		d := Delivery{WebhookID: w.ID, Event: event, Status: status, At: at}
		if err != nil {
			d.Status = 0 // transport failure: no honest status to record
		}
		e.mu.Lock()
		e.deliveries = append(e.deliveries, d)
		e.mu.Unlock()
		out = append(out, d)
	}
	return out
}

// Webhooks lists a tenant's subscriptions.
func (e *Engine) Webhooks(tenantID string) []Webhook {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Webhook
	for _, w := range e.webhooks {
		if w.TenantID == tenantID {
			out = append(out, *w)
		}
	}
	return out
}

// Package webhk implements INT-09 / §6.5: signed webhooks with HMAC-SHA256,
// per-endpoint secrets, event filtering, and delivery log.
package webhk

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

// SignatureHeader carries the HMAC-SHA256 signature over the raw body.
const SignatureHeader = "X-PFA-Signature"

type Endpoint struct {
	ID       string   `json:"id"`
	TenantID string   `json:"tenant_id"`
	URL      string   `json:"url"`
	Secret   string   `json:"-"`
	Events   []string `json:"events"`
	Active   bool     `json:"active"`
}

type Delivery struct {
	ID         string `json:"id"`
	EndpointID string `json:"endpoint_id"`
	Event      string `json:"event"`
	Payload    []byte `json:"payload"`
	Signature  string `json:"signature"`
	Delivered  bool   `json:"delivered"`
	// Attempts records how many HTTP attempts were made (1..maxAttempts);
	// StatusCode is the final HTTP status (0 on transport failure); Error
	// holds the terminal transport error, if any.
	Attempts   int       `json:"attempts"`
	StatusCode int       `json:"status_code"`
	Error      string    `json:"error,omitempty"`
	At         time.Time `json:"at"`
}

// Sign computes the X-PFA-Signature header value.
func Sign(secret string, payload []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(payload)
	return "sha256=" + hex.EncodeToString(h.Sum(nil))
}

// VerifySignature lets receivers validate deliveries.
func VerifySignature(secret string, payload []byte, signature string) bool {
	return hmac.Equal([]byte(Sign(secret, payload)), []byte(signature))
}

// Sender is the transport hook: it POSTs payload to url with the signature
// header and returns the final HTTP status code (0 on transport failure)
// and the number of attempts made.
type Sender func(url string, payload []byte, signature string) (status, attempts int, err error)

const (
	maxAttempts  = 3
	sendTimeout  = 5 * time.Second
	retryBackoff = 100 * time.Millisecond // doubled per attempt
)

// NewHTTPSender returns the production sender: a JSON POST with the
// X-PFA-Signature header, a 5s per-attempt timeout and up to maxAttempts
// attempts with exponential backoff. 4xx responses are terminal (not
// retried); 5xx and transport errors are retried. A nil client uses a
// default client with the send timeout.
func NewHTTPSender(client *http.Client) Sender {
	if client == nil {
		client = &http.Client{Timeout: sendTimeout}
	}
	return func(url string, payload []byte, signature string) (int, int, error) {
		var status int
		var err error
		attempts := 0
		backoff := retryBackoff
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			attempts = attempt
			status, err = sendOnce(client, url, payload, signature)
			if err == nil && status < 500 {
				return status, attempts, nil // 2xx/3xx/4xx: terminal
			}
			if attempt < maxAttempts {
				time.Sleep(backoff)
				backoff *= 2
			}
		}
		if err == nil {
			err = fmt.Errorf("webhk: endpoint returned status %d after %d attempts", status, maxAttempts)
		}
		return status, attempts, err
	}
}

func sendOnce(client *http.Client, url string, payload []byte, signature string) (int, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, signature)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

type Dispatcher struct {
	mu         sync.Mutex
	endpoints  map[string]*Endpoint
	deliveries []Delivery
	sender     Sender
	seq        int
}

// NewDispatcher returns a dispatcher. A nil sender selects the production
// HTTP sender (real signed POSTs); use NewTestDispatcher for the log-only
// mode (no network) in tests.
func NewDispatcher(sender Sender) *Dispatcher {
	if sender == nil {
		sender = NewHTTPSender(nil)
	}
	return &Dispatcher{endpoints: map[string]*Endpoint{}, sender: sender}
}

// NewTestDispatcher returns a dispatcher whose sender is a no-op that
// reports success without any network I/O (log-only mode, tests only).
func NewTestDispatcher() *Dispatcher {
	return &Dispatcher{
		endpoints: map[string]*Endpoint{},
		sender:    func(string, []byte, string) (int, int, error) { return 202, 1, nil },
	}
}

func (d *Dispatcher) Register(e Endpoint) *Endpoint {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seq++
	e.ID = fmt.Sprintf("wh-%d", d.seq)
	e.Active = true
	cp := e
	d.endpoints[e.ID] = &cp
	return &cp
}

// Dispatch fans an event out to matching endpoints with signatures. The
// HTTP send happens outside the registry lock so a slow endpoint never
// blocks registrations or the delivery log; Delivered is true only on a
// 2xx response, and attempts/status are recorded honestly.
func (d *Dispatcher) Dispatch(env events.Envelope) []Delivery {
	d.mu.Lock()
	var targets []*Endpoint
	for _, ep := range d.endpoints {
		if !ep.Active || ep.TenantID != env.TenantID {
			continue
		}
		for _, ev := range ep.Events {
			if ev == env.Topic || ev == "*" {
				targets = append(targets, ep)
				break
			}
		}
	}
	d.mu.Unlock()

	var out []Delivery
	for _, ep := range targets {
		body, _ := json.Marshal(env)
		sig := Sign(ep.Secret, body)
		status, attempts, err := d.sender(ep.URL, body, sig)
		dlv := Delivery{
			EndpointID: ep.ID, Event: env.Topic, Attempts: attempts,
			Payload: body, Signature: sig, StatusCode: status, At: time.Now().UTC(),
		}
		if err == nil && status >= 200 && status < 300 {
			dlv.Delivered = true
		} else if err != nil {
			dlv.Error = err.Error()
		}
		d.mu.Lock()
		d.seq++
		dlv.ID = fmt.Sprintf("whd-%d", d.seq)
		d.deliveries = append(d.deliveries, dlv)
		d.mu.Unlock()
		out = append(out, dlv)
	}
	return out
}

func (d *Dispatcher) Deliveries() []Delivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Delivery{}, d.deliveries...)
}

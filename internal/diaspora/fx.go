package diaspora

// fx.go — Wave 33 Track 4: FX rate provider seam for the diaspora
// remittance rail.
//
// Rates are quoted in MICROS: rate_micros = NGN per 1.00 FCY unit scaled
// by 1e6 (1 USD = 1500.000000 NGN -> 1500000000). Conversion is exact
// integer arithmetic: ngn_kobo = amount_cents * rate_micros / 1_000_000
// (floor — the platform never rounds a member's credit UP out of thin
// air; the sub-kobo remainder stays with the float).
//
// Fail-closed by construction: with no provider configured (neither
// DIASPORA_FX_URL nor DIASPORA_FX_STATIC) every quote is refused with
// ErrFXUnavailable (mapped to 503 FX_UNAVAILABLE at the edge) — money
// never moves at a guessed rate.
//
// Providers:
//   - httpProvider  — production seam. GET DIASPORA_FX_URL returns JSON
//     {"USD_NGN": 1500000000, "GBP_NGN": ..., "EUR_NGN": ...} as rate
//     micros. Unreachable host, non-200, malformed JSON or a
//     missing/non-positive rate are all ErrFXUnavailable.
//   - staticProvider — deterministic TEST/DEV provider behind
//     DIASPORA_FX_STATIC='USD:1500000000,GBP:1900000000'. CLEARLY
//     NON-PRODUCTION: it never moves with the market; it exists so dev
//     environments and hermetic tests have a reproducible rate.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// microsPerUnit is the rate-micros scale: 1.00 FCY unit = rate/1e6 NGN.
const microsPerUnit int64 = 1_000_000

// FXProvider resolves the current NGN rate (micros per 1.00 unit) for a
// supported FCY currency. Implementations must be safe for concurrent use.
type FXProvider interface {
	// RateMicros returns NGN micros per 1.00 unit of currency
	// (USD|GBP|EUR) or ErrFXUnavailable / ErrBadCurrency.
	RateMicros(ctx context.Context, currency string) (int64, error)
	// Describe labels the provider for the ops fx-status surface
	// (e.g. "static-test", "http"). Static is labelled NON-PRODUCTION.
	Describe() string
}

// ErrFXUnavailable fails every quote closed when no usable rate exists.
var ErrFXUnavailable = errors.New("diaspora: FX rate unavailable (no provider configured or provider unreachable)")

// Convert applies one rate to an FCY minor-unit amount, returning NGN
// kobo (floor). ngn_kobo = cents * rate_micros / 1e6: cents are 1/100
// unit and kobo are 1/100 NGN, so the 100s cancel. Pure integer math —
// deterministic and replay-safe.
func Convert(amountCents, rateMicros int64) int64 {
	if amountCents <= 0 || rateMicros <= 0 {
		return 0
	}
	return amountCents * rateMicros / microsPerUnit
}

// staticProvider is the deterministic built-in TEST provider
// (DIASPORA_FX_STATIC). NON-PRODUCTION: rates never move; it exists for
// dev rigs and hermetic tests only.
type staticProvider struct{ rates map[string]int64 }

func (p staticProvider) RateMicros(_ context.Context, currency string) (int64, error) {
	r, ok := p.rates[strings.ToUpper(currency)]
	if !ok || r <= 0 {
		return 0, fmt.Errorf("%w: currency %s", ErrFXUnavailable, currency)
	}
	return r, nil
}

func (p staticProvider) Describe() string { return "static-test (NON-PRODUCTION)" }

// StaticRates exposes the configured static rates for the fx-status
// surface (nil when the static provider is not configured).
func (p staticProvider) StaticRates() map[string]int64 {
	out := map[string]int64{}
	for k, v := range p.rates {
		out[k] = v
	}
	return out
}

// httpProvider fetches rates from DIASPORA_FX_URL: GET returns JSON
// {"USD_NGN": <micros>, ...}. Any transport/parse failure fails closed.
type httpProvider struct {
	url    string
	client *http.Client
}

func (p *httpProvider) RateMicros(ctx context.Context, currency string) (int64, error) {
	key := strings.ToUpper(currency)
	switch key {
	case "USD", "GBP", "EUR":
	default:
		return 0, ErrBadCurrency
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrFXUnavailable, err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrFXUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("%w: provider status %d", ErrFXUnavailable, resp.StatusCode)
	}
	var body map[string]int64
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrFXUnavailable, err)
	}
	r := body[key+"_NGN"]
	if r <= 0 {
		return 0, fmt.Errorf("%w: no %s_NGN rate", ErrFXUnavailable, key)
	}
	return r, nil
}

func (p *httpProvider) Describe() string { return "http " + p.url }

// FXProviderFromEnv resolves the configured provider:
// DIASPORA_FX_STATIC (test/dev, parsed first so a dev rig can never
// accidentally hit a real rate feed) then DIASPORA_FX_URL. ok=false when
// neither is set — callers fail closed.
func FXProviderFromEnv() (p FXProvider, ok bool) {
	if s := strings.TrimSpace(os.Getenv("DIASPORA_FX_STATIC")); s != "" {
		rates, err := parseStaticFX(s)
		if err == nil && len(rates) > 0 {
			return staticProvider{rates: rates}, true
		}
		// A malformed static spec is a configuration error: fail closed,
		// never fall through to a provider the operator did not ask for.
		return nil, false
	}
	if u := strings.TrimSpace(os.Getenv("DIASPORA_FX_URL")); u != "" {
		return &httpProvider{url: u, client: &http.Client{Timeout: 5 * time.Second}}, true
	}
	return nil, false
}

// parseStaticFX parses "USD:1500000000,GBP:1900000000" into rate micros.
func parseStaticFX(spec string) (map[string]int64, error) {
	out := map[string]int64{}
	for _, pair := range strings.Split(spec, ",") {
		kv := strings.SplitN(strings.TrimSpace(pair), ":", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("diaspora: bad DIASPORA_FX_STATIC pair %q (want CUR:micros)", pair)
		}
		cur := strings.ToUpper(strings.TrimSpace(kv[0]))
		switch cur {
		case "USD", "GBP", "EUR":
		default:
			return nil, fmt.Errorf("diaspora: bad DIASPORA_FX_STATIC currency %q", cur)
		}
		r, err := strconv.ParseInt(strings.TrimSpace(kv[1]), 10, 64)
		if err != nil || r <= 0 {
			return nil, fmt.Errorf("diaspora: bad DIASPORA_FX_STATIC rate %q", kv[1])
		}
		out[cur] = r
	}
	return out, nil
}

// api-gateway: BFF for channels, tenant routing, rate limits, webhook
// dispatch (§4; p95 <300ms target, per-tenant keys, NFR-02).
// Tranche 8: path-prefix reverse-proxy routing to backend services with
// env-driven service discovery, aggregated /readyz across backends, and
// the shared httpsrv server (probes, request IDs, graceful shutdown).
//
// Route-coverage wave: EVERY public API route now transits the gateway.
// The route table below maps each first-class /api/v1 noun (plus the
// contested deeper paths) to its owning service. Backends fall into two
// path conventions:
//
//   - member-svc mounts the documented API natively under /api/v1/...
//     (stripAPI=false — the path is forwarded unchanged);
//   - every other service mounts its surface under /v1/..., so the
//     gateway rewrites /api/v1/... -> /v1/... before forwarding
//     (stripAPI=true).
//
// Go 1.22+ ServeMux longest-match resolution arbitrates the contested
// nouns: e.g. "POST /api/v1/statements/verify" (member-svc HMAC verify)
// wins over the statement subtree, while GET /api/v1/statements/verify
// falls through to cmd/statement.
package main

import (
	"context"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/stream"
	"github.com/munisp/pfaengine/internal/webhk"
)

// tokenBucket is a simple per-tenant rate limiter.
type tokenBucket struct {
	mu     sync.Mutex
	tokens map[string]int
	last   map[string]time.Time
	rate   int // tokens per second
	burst  int
}

func newBucket(rate, burst int) *tokenBucket {
	return &tokenBucket{tokens: map[string]int{}, last: map[string]time.Time{}, rate: rate, burst: burst}
}

func (b *tokenBucket) Allow(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	toks, ok := b.tokens[key]
	if !ok {
		toks = b.burst
	}
	if last, ok := b.last[key]; ok {
		toks += int(now.Sub(last).Seconds()) * b.rate
		if toks > b.burst {
			toks = b.burst
		}
	}
	b.last[key] = now
	if toks <= 0 {
		return false
	}
	b.tokens[key] = toks - 1
	return true
}

// backend is an upstream service mount resolved from the environment.
type backend struct {
	name     string
	pattern  string // mux pattern; may carry a method prefix ("POST /...")
	subtree  bool   // also mount pattern+"/" (prefix routing)
	stripAPI bool   // forward /api/v1/... to the backend as /v1/...
	base     *url.URL
}

// routePath returns the pattern without its optional method prefix (used
// by the contract/coverage tests).
func (b backend) routePath() string {
	if i := strings.IndexByte(b.pattern, ' '); i >= 0 {
		return b.pattern[i+1:]
	}
	return b.pattern
}

// backendSpec is the env-driven row of the route table.
type backendSpec struct {
	name     string
	pattern  string
	subtree  bool
	stripAPI bool
	env      string
	def      string
}

// backendSpecs is the full gateway route table: every public API noun
// routed to its owning service. Contested paths are mounted as exact (or
// method-scoped) patterns so ServeMux longest-match picks the documented
// owner; the /api/v1/members subtree stays on member-svc, which owns the
// balance/statement/alive/locale/cases surface exercised by scripts/e2e.sh.
var backendSpecs = []backendSpec{
	// ---- member-svc (monolith domain surface, native /api/v1 mounts) ----
	{"member-svc", "/api/v1/contributions/upload", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "POST /api/v1/statements/verify", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "GET /api/v1/audit/export", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/funds/performance", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/funds/{id}/nav/series", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Fund prices are published to member-svc, whose registry feeds performance,
	// nav/series, projections and holdings; under the /api/v1/funds subtree they
	// went to fund-pricing and never reached those reads.
	{"member-svc", "POST /api/v1/funds/{id}/nav", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "POST /api/v1/signup", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/members", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/recon", true, false, "RECON_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/onboarding", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/mpg", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/ppf", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/pencare", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/investment", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/advisory", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/escalation", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/roundup", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/glidepath", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/literacy", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/mortgage", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/claimsfast", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/succession", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/fraud", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/ml", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/readiness", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/diaspora", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 33: member-facing innovations. The partner credit-score mount
	// is API-key-authed inside the handler (public bearer mount on
	// member-svc); the gateway still strips inbound auth headers for it
	// like every other route.
	{"member-svc", "/api/v1/advisor", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/unions", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/proof", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/solvency", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/credit-score", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/partner", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 7: Fund VII FCY return surface (member-scoped /members/{id}/fcy/*
	// rides the /api/v1/members subtree above).
	{"member-svc", "/api/v1/fcy", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/agents", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 10: vendor instant-rail settlement webhooks (HMAC-verified
	// service-side; also a gatewayPublicPath) + staff ops tooling.
	{"member-svc", "/api/v1/webhooks", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/ops", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 13 (Track E): M&A book-migration suite on member-svc; the
	// benefits-SLA report is a member-svc route (read-computed over
	// benefit-claim snapshots), mounted exactly so ServeMux longest-match
	// wins over the cmd/reporting /api/v1/reports subtree below.
	{"member-svc", "/api/v1/migration", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "GET /api/v1/reports/benefits-sla", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 18: Mojaloop DFSP connector (docs/MOJALOOP.md) — hub-facing
	// FSPIOP endpoints + staff payout/status on member-svc.
	{"member-svc", "/api/v1/mojaloop", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/benefits", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 20: action-bound liveness pairing (docs/LIVENESS.md) — challenge
	// issue + verify on member-svc; distinct from kyc-svc /v1/kyc/liveness.
	{"member-svc", "/api/v1/liveness", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 15 (Track A): RBBRFA bond redemption fund accounts on
	// member-svc (funds, allocations, redemptions, funded-ratio report).
	{"member-svc", "/api/v1/bond-funds", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 15 (Track B): accrued-rights actuarial valuation on member-svc
	// (valuation runs, dual-control review/submit, redemption hook,
	// Outstanding liability seam, bond-documentation CSV export).
	{"member-svc", "/api/v1/accrued", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 15 (Track C): ISPO (Irrevocable Standing Payment Order)
	// register + deduction schedule on member-svc (instruments,
	// executions, dual-controlled waivers, compliance report).
	{"member-svc", "/api/v1/ispo", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 13 (lead): remaining new member-svc nouns — e-sign (R1),
	// NDPA/VAPT compliance (R4/R5), autopay plans (C1), PPP SLA (R2),
	// annuity marketplace + withdrawal schedules (C3).
	{"member-svc", "/api/v1/esign", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/compliance", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/autopay-plans", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/micropension", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/annuity", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/withdrawal-schedules", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// Wave 10: member-svc retirees routes under /api/v1/tenants — ServeMux
	// longest-match wins over the broader identity subtree below.
	{"member-svc", "/api/v1/tenants/{tenant}/retirees", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/embedded", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/regfile", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/esg", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/cases", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/crm", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/ekyc", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/kyb", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/payroll", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/pencom", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/jobs", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/pricing", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/partners", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/geo", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/ussd", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/forms", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/documents", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/branches", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/appointments", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/disclosures", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/news", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member-svc", "/api/v1/tenancy", true, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	// ---- cmd/member (RSA registry; native /v1 mounts → strip /api) ----
	{"member", "/api/v1/members/{id}", false, true, "MEMBER_CORE_SERVICE_URL", "http://member:8083"},
	// Opening an account goes to member-svc, whose registry the member
	// screens read (it re-checks the NIN before opening).
	{"member-svc", "POST /api/v1/members/{id}/rsa", false, false, "MEMBER_SERVICE_URL", "http://member-svc:8096"},
	{"member", "/api/v1/members/{id}/rsa", false, true, "MEMBER_CORE_SERVICE_URL", "http://member:8083"},
	{"member", "/api/v1/rsa", true, true, "MEMBER_CORE_SERVICE_URL", "http://member:8083"},
	{"member", "/api/v1/rsas", true, true, "MEMBER_CORE_SERVICE_URL", "http://member:8083"},
	// ---- cmd/contribution ----
	{"contribution", "/api/v1/contributions", true, true, "CONTRIBUTION_SERVICE_URL", "http://contribution:8084"},
	{"contribution", "/api/v1/employers/{id}/schedules", false, true, "CONTRIBUTION_SERVICE_URL", "http://contribution:8084"},
	{"contribution", "/api/v1/members/{id}/contributions", false, true, "CONTRIBUTION_SERVICE_URL", "http://contribution:8084"},
	// ---- cmd/reconciliation ----
	{"reconciliation", "/api/v1/reconciliation", true, true, "RECONCILIATION_SERVICE_URL", "http://reconciliation:8085"},
	// ---- cmd/ledger ----
	{"ledger", "/api/v1/ledger", true, true, "LEDGER_SERVICE_URL", "http://ledger:8086"},
	// ---- cmd/statement ----
	{"statement", "/api/v1/statements", true, true, "STATEMENT_SERVICE_URL", "http://statement:8087"},
	{"statement", "/api/v1/members/{id}/statement.pdf", false, true, "STATEMENT_SERVICE_URL", "http://statement:8087"},
	// ---- cmd/reporting ----
	{"reporting", "/api/v1/reports", true, true, "REPORTING_SERVICE_URL", "http://reporting:8088"},
	// ---- cmd/notification (incl. the public Meta webhook callback) ----
	{"notification", "/api/v1/notifications", true, true, "NOTIFICATION_SERVICE_URL", "http://notification:8089"},
	{"notification", "/webhooks/whatsapp", true, false, "NOTIFICATION_SERVICE_URL", "http://notification:8089"},
	// ---- cmd/audit ----
	{"audit", "/api/v1/audit", true, true, "AUDIT_SERVICE_URL", "http://audit:8090"},
	// ---- cmd/employer-portal ----
	{"employer-portal", "/api/v1/employers", true, true, "EMPLOYER_PORTAL_SERVICE_URL", "http://employer-portal:8091"},
	// ---- cmd/benefit (documented as /v1/claims + /v1/death-claims) ----
	{"benefit", "/api/v1/claims", true, true, "BENEFIT_SERVICE_URL", "http://benefit:8092"},
	{"benefit", "/api/v1/death-claims", true, true, "BENEFIT_SERVICE_URL", "http://benefit:8092"},
	// ---- cmd/transfer ----
	{"transfer", "/api/v1/transfers", true, true, "TRANSFER_SERVICE_URL", "http://transfer:8093"},
	// ---- cmd/analytics-svc (read-only marts; staff only, checked there) ----
	{"analytics-svc", "/api/v1/analytics", true, true, "ANALYTICS_SERVICE_URL", "http://analytics-svc:8097"},
	// ---- cmd/fund-pricing ----
	{"fund-pricing", "/api/v1/funds", true, true, "FUND_PRICING_SERVICE_URL", "http://fund-pricing:8094"},
	{"fund-pricing", "/api/v1/rsas/{id}/value", false, true, "FUND_PRICING_SERVICE_URL", "http://fund-pricing:8094"},
	// ---- cmd/kyc ----
	{"kyc", "/api/v1/kyc", true, true, "KYC_SERVICE_URL", "http://kyc:8082"},
	// ---- cmd/identity (login is the only anonymous route, enforced
	// service-side by RequireAuth — see cmd/identity) ----
	{"identity", "/api/v1/login", true, true, "IDENTITY_SERVICE_URL", "http://identity:8081"},
	{"identity", "/api/v1/tenants", true, true, "IDENTITY_SERVICE_URL", "http://identity:8081"},
	{"identity", "/api/v1/staff", true, true, "IDENTITY_SERVICE_URL", "http://identity:8081"},
	{"identity", "/api/v1/accounts", true, true, "IDENTITY_SERVICE_URL", "http://identity:8081"},
	{"identity", "/api/v1/consents", true, true, "IDENTITY_SERVICE_URL", "http://identity:8081"},
	// ---- cmd/scheduler (job-run introspection; triggers live on member-svc) ----
	{"scheduler", "GET /api/v1/jobs/runs", false, true, "SCHEDULER_SERVICE_URL", "http://scheduler:8098"},
}

// backends resolves service URLs from env vars (one per service), falling
// back to the docker-compose/k8s ClusterIP defaults.
func backends() []backend {
	out := make([]backend, 0, len(backendSpecs))
	for _, s := range backendSpecs {
		u, err := url.Parse(httpsrv.Getenv(s.env, s.def))
		if err != nil {
			continue // invalid env URL: leave route unmounted rather than crash
		}
		out = append(out, backend{
			name:     s.name,
			pattern:  s.pattern,
			subtree:  s.subtree,
			stripAPI: s.stripAPI,
			base:     u,
		})
	}
	return out
}

// proxyFor builds a reverse proxy that forwards the path (rewriting
// /api/v1/... -> /v1/... for backends that mount the bare API) and
// surfaces upstream failures in the canonical error envelope.
func proxyFor(b backend) http.Handler {
	p := httputil.NewSingleHostReverseProxy(b.base)
	director := p.Director
	p.Director = func(r *http.Request) {
		director(r)
		if b.stripAPI {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api/")
			if !strings.HasPrefix(r.URL.Path, "/") {
				r.URL.Path = "/" + r.URL.Path
			}
			r.URL.RawPath = ""
		}
	}
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		httpsrv.WriteError(w, http.StatusBadGateway, "UPSTREAM_UNAVAILABLE", err)
	}
	return p
}

// allReady reports whether every distinct backend base answers /healthz.
func allReady(bs []backend) func() bool {
	client := &http.Client{Timeout: 2 * time.Second}
	return func() bool {
		seen := map[string]bool{}
		for _, b := range bs {
			if seen[b.base.String()] {
				continue
			}
			seen[b.base.String()] = true
			resp, err := client.Get(b.base.String() + "/healthz")
			if err != nil {
				return false
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return false
			}
		}
		return true
	}
}

func main() {
	// Auth-hardening: the gateway verifies every bearer token at the edge
	// and strips client-supplied identity headers. SIGNING_SECRET must match
	// the identity issuer; boot fails closed in strict mode when it is unset.
	devMode := httpsrv.DevModeEnabled()
	signingSecret, err := httpsrv.SecretFromEnv("SIGNING_SECRET", "dev-signing-secret-0123456789", devMode)
	if err != nil {
		log.Fatalf("api-gateway: %v", err)
	}
	if devMode {
		log.Printf("api-gateway: WARNING AUTH_DEV_MODE=true — client identity headers are trusted; NEVER use in production")
	}
	verifier := authn.NewVerifier(signingSecret)

	// Event backbone (AR-01): the four topics the gateway fans out to
	// tenant webhooks. With KAFKA_BROKERS set, stream consumers drive
	// dispatch (lazy connect, retry-with-backoff — a down broker at boot
	// only warns); otherwise the in-process bus is used (dev/tests).
	bus := events.NewBus()
	disp := webhk.NewDispatcher(nil) // nil = production HMAC-signed HTTP sender
	brokers := httpsrv.Getenv("KAFKA_BROKERS", "")
	var kafkaPub *stream.Publisher
	if brokers != "" {
		kafkaPub = stream.NewPublisher(brokers)
		defer kafkaPub.Close()
		log.Printf("api-gateway: KAFKA_BROKERS set — consuming %d topics for webhook dispatch", len(dispatchedTopics))
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		for _, t := range dispatchedTopics {
			stream.Subscribe(ctx, brokers, t, "api-gateway", func(e events.Envelope) { disp.Dispatch(e) })
		}
	} else {
		wireDispatch(bus, disp)
	}
	limiter := newBucket(50, 100)

	mux := http.NewServeMux()

	// Full route coverage: every public API route transits the gateway.
	// ServeMux longest-match arbitrates contested nouns (see backendSpecs).
	bs := backends()
	for _, b := range bs {
		p := proxyFor(b)
		mux.Handle(b.pattern, p)
		if b.subtree {
			mux.Handle(b.pattern+"/", p)
		}
	}

	// Webhook management + dev event ingress (tenant-scoped, rate limited).
	tenantMux := http.NewServeMux()
	tenantMux.HandleFunc("POST /v1/webhooks", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			URL    string   `json:"url"`
			Secret string   `json:"secret"`
			Events []string `json:"events"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		ep := disp.Register(webhk.Endpoint{TenantID: appx.TenantOf(r), URL: in.URL, Secret: in.Secret, Events: in.Events})
		appx.JSON(w, 201, ep)
	})
	tenantMux.HandleFunc("GET /v1/webhooks/deliveries", func(w http.ResponseWriter, r *http.Request) {
		appx.JSON(w, 200, disp.Deliveries())
	})
	// Dev event ingress: publishes onto the configured backbone (Kafka in
	// production, in-process bus in dev).
	tenantMux.HandleFunc("POST /v1/events", func(w http.ResponseWriter, r *http.Request) {
		var e events.Envelope
		if err := appx.Decode(r, &e); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		e.TenantID = appx.TenantOf(r)
		if kafkaPub != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			if err := kafkaPub.Publish(ctx, e); err != nil {
				appx.Err(w, http.StatusBadGateway, "EVENT_BUS_UNAVAILABLE", err)
				return
			}
		} else {
			bus.Publish(e)
		}
		appx.JSON(w, 202, map[string]string{"status": "published"})
	})
	mux.Handle("/v1/", httpsrv.Tenant(rateLimited(limiter, tenantMux)))

	// Tranche 10 security chain: headers -> per-IP rate limit -> body cap.
	var handler http.Handler = mux
	handler = edgeAuth(verifier, devMode)(handler)
	handler = httpsrv.MaxBody(10 << 20)(handler)
	handler = httpsrv.RateLimit(200, 400)(handler)
	handler = httpsrv.SecurityHeaders(handler)

	srv := httpsrv.New("api-gateway", ":"+httpsrv.Getenv("PORT", "8080"), handler,
		httpsrv.WithReady(allReady(bs)))
	log.Fatal(srv.Run())
}

// dispatchedTopics are the backbone topics the gateway fans out to tenant
// webhooks (Kafka consumer group "api-gateway" in production, in-process
// bus subscriptions in dev).
var dispatchedTopics = []string{
	events.TopicContributionPosted,
	events.TopicKYCVerified,
	events.TopicClaimDecided,
	events.TopicTransferStateChanged,
}

// wireDispatch subscribes the webhook dispatcher to the dispatched topics
// on the in-process bus (dev mode; Kafka consumers do the same in prod).
func wireDispatch(bus *events.Bus, disp *webhk.Dispatcher) {
	for _, t := range dispatchedTopics {
		bus.Subscribe(t, func(e events.Envelope) { disp.Dispatch(e) })
	}
}

// Routes returns the gateway's route table for the OpenAPI contract test:
// concrete routes as "METHOD /path" and reverse-proxy mounts as
// "PROXY /path" (method prefixes stripped — the proxy is method-agnostic
// unless the mount pattern carries one).
func Routes() []string {
	out := []string{
		"POST /v1/webhooks",
		"GET /v1/webhooks/deliveries",
		"POST /v1/events",
	}
	for _, b := range backends() {
		out = append(out, "PROXY "+b.routePath())
	}
	return out
}

func rateLimited(b *tokenBucket, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !b.Allow(httpsrv.TenantOf(r)) {
			httpsrv.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED",
				errString("rate limit exceeded"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

type errString string

func (e errString) Error() string { return string(e) }

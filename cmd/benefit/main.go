// benefit-service: claims workflow, maker-checker, custodian instructions
// (§4 Phase 2, FR-401, SCM-06/07). Payouts move real money: payment
// instructions post a double-entry debit of the member RSA against a
// tenant PAYOUT-CLEARING account on the shared ledger (INT-05), and
// paid confirmations settle the clearing account to PAYOUT-SETTLED so it
// always nets to zero.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/death"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/stream"
)

func main() {
	// Auth-hardening (Wave 5): strict verified-claims mode is the default;
	// AUTH_DEV_MODE=true keeps the header bridge for local dev and the
	// legacy e2e harnesses, with a loud warning.
	devMode := httpsrv.DevModeEnabled()
	if devMode {
		log.Printf("benefit: WARNING AUTH_DEV_MODE=true — dev secrets and header trust active; NEVER use in production")
	}
	signingSecret, err := httpsrv.SecretFromEnv("SIGNING_SECRET", "dev-signing-secret-0123456789", devMode)
	if err != nil {
		log.Fatalf("benefit: %v", err)
	}
	verifier := authn.NewVerifier(signingSecret)

	svc := benefit.NewService()
	aud := audit.NewStore()
	// Shared ledger engine backed by the Postgres durable journal
	// (Wave 2 single ledger authority): payout debits hit the same
	// member-rsa:{id} accounts contributions credit.
	lg := ledger.New()
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("benefit: store: %v", err)
		}
		lg.AttachRepo(store.NewLedgerRepo(db))
		// Wave 5 (0017): payout account opens land in the durable
		// ledger_account registry.
		lg.AttachAccountRecorder(store.NewLedgerAccountRepo(db))
		// Wave 6: audit hash chain writes through to the durable WORM
		// audit_event table (fork-safe per-tenant serialization).
		audit.OnError = func(err error) { log.Printf("benefit: audit write-through: %v", err) }
		aud.AttachRepo(store.NewAuditRepo(db))
		ledger.OnError = func(err error) { log.Printf("benefit: ledger write-through: %v", err) }
		log.Printf("benefit: ledger write-through to Postgres (single ledger authority)")
		// Wave 4: claim store persistence — claims write through to the
		// snapshot store and rehydrate on boot so SUBMITTED/INSTRUCTED/PAID
		// status and ledger references (PAYOUT:/SETTLE:{claimID}) survive
		// restarts. Restore runs before the server accepts traffic.
		snapRepo := store.NewSnapshotRepo(db)
		svc.AttachSink(snapRepo)
		persist.OnError = func(err error) { log.Printf("benefit: snapshot persist: %v", err) }
		tenantList := appx.Env("CASEMGMT_TENANTS", appx.Env("DEFAULT_TENANT", "demo"))
		for _, t := range strings.Split(tenantList, ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			snaps, err := snapRepo.LoadSnapshots(context.Background(), t)
			if err != nil {
				log.Printf("benefit: snapshot load %s: %v", t, err)
				continue
			}
			if err := svc.Restore(snaps); err != nil {
				log.Printf("benefit: claim restore %s: %v", t, err)
			}
		}
	} else {
		log.Printf("benefit: DATABASE_URL unset — ledger and claim store are in-memory only")
	}
	svc.AttachLedger(lg)

	// FR-512/BR-20: death-benefit claims engine. Approval wires the standard
	// payout path (benefit claim -> custodian instruction -> ledger debit of
	// the deceased member's RSA against PAYOUT-CLEARING).
	dth := death.NewEngine()

	// Wave 3 event backbone: Kafka-backed bus when KAFKA_BROKERS is set,
	// in-process bus otherwise. Engines publish after their locks release.
	var bus events.Publisher = events.NewBus()
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
		bus = stream.NewPublisher(brokers).BusAdapter()
		log.Printf("benefit: event backbone: Kafka publisher (%s)", brokers)
	}
	svc.SetBus(bus)
	dth.SetBus(bus)

	appx.Serve("benefit", appx.Env("PORT", "8092"), secure(verifier, devMode, newMux(svc, aud, lg, dth)))
}

// benefitPublicPath is the anonymous allowlist: the health/readiness
// probes ONLY (registered by appx.Health). Every /v1/* route requires a
// verified bearer token (strict mode) or dev-mode claims reified from the
// legacy identity headers (AUTH_DEV_MODE=true).
func benefitPublicPath(r *http.Request) bool {
	return r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/readyz")
}

// secure wraps the benefit mux with verified-claims auth INSIDE tenant
// resolution — the same chain order as cmd/identity
// (appx.TenantMiddleware outermost, then RequireAuth, then the mux).
// Tenant resolution stays outermost so a missing tenant is a 400
// TENANT_REQUIRED before any 401, and appx.TenantOf(r) is always
// available to the auth middleware and handlers.
func secure(v authn.Verifier, devMode bool, next http.Handler) http.Handler {
	return appx.TenantMiddleware(httpsrv.RequireAuth(v, devMode, benefitPublicPath)(next))
}

func newMux(svc *benefit.Service, aud *audit.Store, lg *ledger.Ledger, dth *death.Engine) *http.ServeMux {
	mux := http.NewServeMux()
	appx.Health(mux, "benefit")

	mux.HandleFunc("POST /v1/claims", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			RSAID       string `json:"rsa_id"`
			Type        string `json:"type"`
			AmountKobo  int64  `json:"amount_kobo"`
			BalanceKobo int64  `json:"balance_kobo"`
			AgeYears    int    `json:"age_years"`
			TermMonths  int    `json:"term_months"`
			RuleVersion string `json:"rule_version"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		// The submitter identity comes from the verified claims ONLY (the
		// body's legacy "actor" field is no longer honoured — it was a
		// self-asserted identity anyone could forge).
		c, err := svc.Submit(appx.TenantOf(r), in.RSAID, benefit.ClaimType(in.Type),
			money.Kobo(in.AmountKobo), money.Kobo(in.BalanceKobo), in.AgeYears, in.TermMonths, in.RuleVersion, actor)
		if err != nil {
			appx.Err(w, 422, "CLAIM_REJECTED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: actor, Action: "claim.submitted", EntityType: "claim", EntityID: c.ID, After: c})
		appx.JSON(w, 201, c)
	})

	mux.HandleFunc("POST /v1/claims/{id}/decision", func(w http.ResponseWriter, r *http.Request) {
		// Dual control (SCM-06): the approver identity is the verified
		// claims subject — svc.Decide enforces approver != submitter.
		approver, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			Approver string `json:"approver"` // legacy; must match the verified identity when sent
			Approve  bool   `json:"approve"`
			Reason   string `json:"reason"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if in.Approver != "" && in.Approver != approver {
			// Fail closed rather than silently overriding a conflicting
			// self-asserted approver — a mismatch smells like a forgery.
			appx.Err(w, 403, "APPROVER_MISMATCH", errS("approver must be the authenticated staff identity"))
			return
		}
		c, err := svc.Decide(appx.Path(r, "id"), approver, in.Approve, in.Reason)
		if err != nil {
			appx.Err(w, 422, "DECISION_FAILED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: approver, Action: "claim.decided", EntityType: "claim", EntityID: c.ID, After: c})
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("POST /v1/claims/{id}/instruct-payment", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct{ CustodianRef string }
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		id := appx.Path(r, "id")
		// Read-through: merge durable entries from other services (e.g.
		// contributions posted by member-svc) before balance validation.
		if n, err := lg.Restore(r.Context(), appx.TenantOf(r)); err != nil {
			log.Printf("benefit: ledger restore: %v", err)
		} else if n > 0 {
			log.Printf("benefit: ledger restore: merged %d durable entries", n)
		}
		if err := svc.InstructPayment(id, in.CustodianRef); err != nil {
			switch {
			case errors.Is(err, benefit.ErrNotFound):
				appx.Err(w, 404, "NOT_FOUND", err)
			case errors.Is(err, benefit.ErrInsufficientBalance):
				appx.Err(w, 422, "INSUFFICIENT_BALANCE", err)
			case errors.Is(err, benefit.ErrBadState):
				appx.Err(w, 409, "BAD_STATE", err)
			default:
				appx.Err(w, 422, "INSTRUCT_FAILED", err)
			}
			return
		}
		c, _ := svc.Get(id)
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: actor, Action: "claim.payment_instructed", EntityType: "claim", EntityID: id, After: c})
		appx.JSON(w, 200, map[string]string{"status": "PAYMENT_INSTRUCTED", "ledger_entry_id": c.LedgerEntryID})
	})

	mux.HandleFunc("POST /v1/claims/{id}/confirm-paid", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			PaymentRef string `json:"payment_ref"`
			Evidence   string `json:"evidence"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		id := appx.Path(r, "id")
		ref := in.PaymentRef
		if ref == "" {
			ref = in.Evidence
		}
		if err := svc.ConfirmPaid(id, ref); err != nil {
			switch {
			case errors.Is(err, benefit.ErrNotFound):
				appx.Err(w, 404, "NOT_FOUND", err)
			case errors.Is(err, benefit.ErrBadState):
				appx.Err(w, 409, "BAD_STATE", err)
			default:
				appx.Err(w, 422, "CONFIRM_FAILED", err)
			}
			return
		}
		c, _ := svc.Get(id)
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: actor, Action: "claim.paid", EntityType: "claim", EntityID: id, After: c})
		appx.JSON(w, 200, c)
	})

	// Member-facing read: any authenticated caller may check claim status,
	// but non-staff callers are scoped to their OWN records — a member may
	// only read a claim whose RSA is covered by their verified claims.
	// Wave 6: the identity service resolves the account→member→RSA linkage
	// at login and embeds the caller's RSA IDs in the token (rsa_ids
	// claim), so this check is stateless; the legacy subject/actor ==
	// rsa_id convention (dev bridge, RSA-PIN-subject tokens) is kept by
	// authn.OwnsRSA. Members with no resolved linkage get NO rsa_ids and
	// fail closed (403) — access is never silently widened.
	mux.HandleFunc("GET /v1/claims/{id}", func(w http.ResponseWriter, r *http.Request) {
		c, ok := svc.Get(appx.Path(r, "id"))
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errS("claim not found"))
			return
		}
		if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
			if !cl.OwnsRSA(c.RSAID) {
				appx.Err(w, 403, "FORBIDDEN", errS("members may only read their own claims"))
				return
			}
		}
		appx.JSON(w, 200, c)
	})

	// ---- Death-benefit claims (FR-512 / BR-20) -----------------------------
	// Staff-gated on the VERIFIED claims (RequireAuth): submit -> verify
	// docs + NOK KYC -> approve (maker-checker, approver != submitter) ->
	// payout through the standard benefit clearing path, debiting the
	// deceased member's RSA. Reads are staff-only today: a death claim
	// exposes the deceased member's data and NOK KYC status, and the
	// service has no next-of-kin identity mapping to scope by (access is
	// deliberately NOT widened — see docs/SECURITY.md).

	mux.HandleFunc("POST /v1/death-claims", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			RSAID        string `json:"rsa_id"`
			DeceasedName string `json:"deceased_name"`
			DocType      string `json:"doc_type"` // WILL_PROBATE | LETTER_OF_ADMIN
			NOKID        string `json:"nok_id"`
			AmountKobo   int64  `json:"amount_kobo"` // 0 = full RSA balance at payout
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		dt, err := parseDocType(in.DocType)
		if err != nil {
			appx.Err(w, 400, "BAD_DOC_TYPE", err)
			return
		}
		if in.RSAID == "" || in.DeceasedName == "" {
			appx.Err(w, 400, "BAD_REQUEST", errS("rsa_id and deceased_name are required"))
			return
		}
		c, err := dth.Submit(appx.TenantOf(r), in.RSAID, in.DeceasedName, dt, in.NOKID, money.Kobo(in.AmountKobo), actor)
		if err != nil {
			appx.Err(w, 422, "CLAIM_REJECTED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: actor, Action: "death_claim.submitted", EntityType: "death_claim", EntityID: c.ID, After: c})
		appx.JSON(w, 201, c)
	})

	mux.HandleFunc("GET /v1/death-claims", func(w http.ResponseWriter, r *http.Request) {
		if !requireStaff(w, r) {
			return
		}
		appx.JSON(w, 200, map[string]any{"claims": dth.List(appx.TenantOf(r), death.ClaimStatus(r.URL.Query().Get("status")))})
	})

	mux.HandleFunc("GET /v1/death-claims/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !requireStaff(w, r) {
			return
		}
		c, ok := dth.Get(appx.TenantOf(r), appx.Path(r, "id"))
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errS("death claim not found"))
			return
		}
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("POST /v1/death-claims/{id}/verify-docs", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			NOKKYCPassed bool `json:"nok_kyc_passed"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		c, err := dth.VerifyDocs(appx.TenantOf(r), appx.Path(r, "id"), actor, in.NOKKYCPassed)
		switch {
		case errors.Is(err, death.ErrNotFound):
			appx.Err(w, 404, "NOT_FOUND", err)
			return
		case errors.Is(err, death.ErrAlreadyVerified):
			appx.Err(w, 409, "ALREADY_VERIFIED", err)
			return
		case err != nil:
			appx.Err(w, 422, "VERIFY_FAILED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: actor, Action: "death_claim.docs_verified", EntityType: "death_claim", EntityID: c.ID, After: c})
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("POST /v1/death-claims/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		approver, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			CustodianRef string `json:"custodian_ref"`
		}
		_ = appx.Decode(r, &in) // empty body is fine
		tenant := appx.TenantOf(r)
		id := appx.Path(r, "id")
		c, err := dth.Approve(tenant, id, approver)
		if errors.Is(err, death.ErrAlreadyApproved) {
			// Retry path: a previous approval succeeded but the payout
			// failed; only an un-paid-out claim may retry.
			c, _ = dth.Get(tenant, id)
			if c != nil && c.BenefitClaimID != "" {
				appx.Err(w, 409, "ALREADY_PAID_OUT", errS("death claim already paid out"))
				return
			}
		} else if err != nil {
			switch {
			case errors.Is(err, death.ErrNotFound):
				appx.Err(w, 404, "NOT_FOUND", err)
			case errors.Is(err, death.ErrMakerChecker):
				appx.Err(w, 403, "MAKER_CHECKER", err)
			case errors.Is(err, death.ErrDocsNotVerified):
				appx.Err(w, 422, "DOCS_NOT_VERIFIED", err)
			default:
				appx.Err(w, 422, "APPROVE_FAILED", err)
			}
			return
		}
		// Payout: debit the deceased member's RSA via the shared ledger
		// (INT-05) through the standard benefit clearing path.
		if n, rerr := lg.Restore(r.Context(), tenant); rerr != nil {
			log.Printf("benefit: ledger restore: %v", rerr)
		} else if n > 0 {
			log.Printf("benefit: ledger restore: merged %d durable entries", n)
		}
		amount := c.AmountKobo
		if amount <= 0 {
			amount = lg.Balance(benefit.RSAAccount(c.RSA)) // full RSA balance
		}
		bc, err := svc.Submit(tenant, c.RSA, benefit.Death, amount, amount, 0, 0, "death-claim/v1", c.SubmittedBy)
		if err != nil {
			appx.Err(w, 422, "PAYOUT_FAILED", err)
			return
		}
		if _, err := svc.Decide(bc.ID, c.ApprovedBy, true, "death claim "+c.ID+" approved"); err != nil {
			appx.Err(w, 422, "PAYOUT_FAILED", err)
			return
		}
		if err := svc.InstructPayment(bc.ID, in.CustodianRef); err != nil {
			switch {
			case errors.Is(err, benefit.ErrInsufficientBalance):
				appx.Err(w, 422, "INSUFFICIENT_BALANCE", err)
			case errors.Is(err, benefit.ErrBadState):
				appx.Err(w, 409, "BAD_STATE", err)
			default:
				appx.Err(w, 422, "PAYOUT_FAILED", err)
			}
			return
		}
		c, _ = dth.RecordPayout(tenant, id, bc.ID, bc.LedgerEntryID)
		aud.Append(audit.Record{TenantID: tenant, Actor: approver, Action: "death_claim.approved", EntityType: "death_claim", EntityID: id, After: c})
		appx.JSON(w, 200, map[string]any{
			"claim": c,
			"payout": map[string]string{
				"benefit_claim_id": bc.ID, "ledger_entry_id": bc.LedgerEntryID,
				"status": "PAYMENT_INSTRUCTED",
			},
		})
	})

	return mux
}

// requireStaff gates a route to verified staff claims (RequireAuth has
// already authenticated the caller or attached dev-mode claims). Raw
// X-Actor headers are NEVER read here — in strict mode the api-gateway
// edge strips them and the token is verified by this service; in
// AUTH_DEV_MODE the middleware reifies them into claims.
func requireStaff(w http.ResponseWriter, r *http.Request) bool {
	if !authn.ClaimsOf(r).HasStaffRole() {
		appx.Err(w, 403, "STAFF_REQUIRED", errS("authenticated staff identity required"))
		return false
	}
	return true
}

// staffActor is requireStaff plus the staff actor identity for audit and
// maker-checker attribution: the claims subject (falling back to the
// claims actor/email). DevClaimsFromHeaders sets Subject = the legacy
// X-Actor value, so the dev bridge preserves the historical identities.
func staffActor(w http.ResponseWriter, r *http.Request) (string, bool) {
	c := authn.ClaimsOf(r)
	if !c.HasStaffRole() {
		appx.Err(w, 403, "STAFF_REQUIRED", errS("authenticated staff identity required"))
		return "", false
	}
	actor := c.Subject
	if actor == "" {
		actor = c.Actor
	}
	if actor == "" {
		appx.Err(w, 403, "STAFF_REQUIRED", errS("staff claims carry no actor identity"))
		return "", false
	}
	return actor, true
}

// parseDocType maps the wire name onto the death.DocType domain value.
func parseDocType(s string) (death.DocType, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "WILL_PROBATE":
		return death.WillProbate, nil
	case "LETTER_OF_ADMIN", "LETTER_OF_ADMINISTRATION":
		return death.LetterOfAdmin, nil
	}
	return death.WillProbate, errS("doc_type must be WILL_PROBATE or LETTER_OF_ADMIN")
}

type errS string

func (e errS) Error() string { return string(e) }

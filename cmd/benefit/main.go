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
	"syscall"
	"os/signal"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/dapr"
	"github.com/munisp/pfaengine/internal/death"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/pencomrails"
	"github.com/munisp/pfaengine/internal/permify"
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
		acctRepo := store.NewLedgerAccountRepo(db)
		lg.AttachAccountRecorder(acctRepo)
		// Wave 6: audit hash chain writes through to the durable WORM
		// audit_event table (fork-safe per-tenant serialization).
		audit.OnError = func(err error) { log.Printf("benefit: audit write-through: %v", err) }
		aud.AttachRepo(store.NewAuditRepo(db))
		ledger.OnError = func(err error) { log.Printf("benefit: ledger write-through: %v", err) }
		log.Printf("benefit: ledger write-through to Postgres (single ledger authority)")
		// Wave 32 (fund-flow atomicity): retry transient write-through
		// failures in the background; LEDGER_PERSIST_MODE=fail_closed
		// makes Post fail rather than accept money into a memory-only
		// journal (this engine is always the primary — no TB switch here).
		retryCtx, stopRetry := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stopRetry()
		lg.StartPersistRetry(retryCtx, 2*time.Second)
		if os.Getenv("LEDGER_PERSIST_MODE") == "fail_closed" {
			lg.SetPersistFailClosed(true)
			log.Printf("benefit: LEDGER_PERSIST_MODE=fail_closed — money never enters a memory-only journal")
		}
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
			// Live-found fix: rehydrate the durable ledger_account
			// registry into the engine. OpenAccount write-through
			// (AttachAccountRecorder) persisted every account, but no
			// boot path re-opened them — Balance() returned 0 for
			// durable member-rsa:{id} accounts, so every payout failed
			// closed (INSUFFICIENT_BALANCE, and ErrNoAccount on Post) on
			// a fresh process. Restore runs before the server accepts
			// traffic, mirroring the claim snapshot restore above.
			accts, err := acctRepo.Accounts(context.Background(), t)
			if err != nil {
				log.Printf("benefit: ledger account restore %s: %v", t, err)
				continue
			}
			for _, a := range accts {
				if err := lg.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
					log.Printf("benefit: ledger account restore %s: %v", a.ID, err)
				}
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

	// Wave 8 (G2/G4): PenCom approval channel for non-delegated s.8(2)
	// applications (death benefits, depleted-RSA en-bloc claims) via the
	// unified PenCas platform. Fail-closed: when unconfigured the
	// pencom-submit route answers 503 RAIL_UNCONFIGURED and claims stay
	// safely blocked pre-payout.
	var cas *pencomrails.PenCasClient
	if pc, err := pencomrails.NewPenCasFromEnv(); err != nil {
		log.Printf("benefit: PenCas channel unconfigured (set PENCAS_URL/PENCAS_KEY[/PENCAS_PFA_CODE]) — s.8(2) PenCom submissions fail closed (503 RAIL_UNCONFIGURED)")
	} else {
		cas = pc
		log.Printf("benefit: PenCom approval channel: PenCas (%s)", pc.BaseURL)
	}

	// Wave 3 event backbone: Kafka-backed bus when KAFKA_BROKERS is set,
	// in-process bus otherwise. Engines publish after their locks release.
	var bus events.Publisher = events.NewBus()
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
		bus = stream.NewPublisher(brokers).BusAdapter()
		log.Printf("benefit: event backbone: Kafka publisher (%s)", brokers)
	}
	// Wave 24 (Dapr, optional sidecar): add the Dapr pub/sub sink
	// alongside the active backbone. Fail-soft like the Kafka BusAdapter:
	// publish failures log-and-continue, claim decisions never block.
	if dcfg := dapr.ConfigFromEnv(); dcfg.Enabled() {
		bus = events.Fanout{bus, dapr.NewBusAdapter(dapr.NewClient(dcfg), "")}
		log.Printf("benefit: dapr pub/sub sink added (pubsub=%s via 127.0.0.1:%d)", dapr.DefaultPubsub, dcfg.HTTPPort)
	}
	svc.SetBus(bus)
	dth.SetBus(bus)

	// Wave 21 (Permify completion): staff-authorization choke point over
	// the claim approval/payout families (authz.go), mounted inside the
	// verified-claims chain. Passthrough unless PERMIFY_URL is set;
	// shadow by default, PERMIFY_MODE=enforce turns decisions live.
	authz, authzMode := permify.NewAuthorizerFromEnv()
	log.Printf("benefit: authorizer: %s", authzMode)

	// Wave 20 pairing rollout: action-paired liveness gates the claim
	// money-movement routes (instruct-payment / confirm-paid at/above
	// LIVENESS_REQUIRED_ABOVE_KOBO). The pairing engine is ALWAYS
	// constructed; when LIVENESS_PAIRING_KEY is unset every ticket issue /
	// verify fails CLOSED (enforced call-sites answer 503), never pass.
	gate := livenessGateFromEnv()
	if len(liveness.PairingKeyFromEnv()) == 0 {
		log.Printf("benefit: liveness: LIVENESS_PAIRING_KEY unset — pairing-enforced payouts fail closed (503) until configured")
	}

	appx.Serve("benefit", appx.Env("PORT", "8092"),
		secure(verifier, devMode, authzMiddleware(authz, authzMode, newMux(svc, aud, lg, dth, cas, gate))))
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

func newMux(svc *benefit.Service, aud *audit.Store, lg *ledger.Ledger, dth *death.Engine, cas *pencomrails.PenCasClient, gate *livenessGate) *http.ServeMux {
	if gate == nil {
		gate = livenessGateFromEnv()
	}
	mux := http.NewServeMux()
	appx.Health(mux, "benefit")

	// Wave 20 pairing rollout: action-bound liveness challenge + verify
	// for the claim payout routes. Mounted under /v1/claims/liveness/*
	// because the gateway owns the top-level /api/v1/liveness surface on
	// member-svc; the /api/v1/claims subtree mount already covers these.
	mux.HandleFunc("POST /v1/claims/liveness/challenges", claimLivenessIssue(gate, aud))
	mux.HandleFunc("POST /v1/claims/liveness/verify", claimLivenessVerify(gate, aud))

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
		var in struct {
			CustodianRef   string
			LivenessTicket string `json:"liveness_ticket"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		id := appx.Path(r, "id")
		// Wave 20 pairing rollout (MoveMoney): instructing payment for a
		// claim at/above the kobo threshold requires a single-use pairing
		// ticket bound to THIS claim (action_type claim.instruct_payment,
		// action_ref = claim id). Unknown claims fall through to the
		// service's own 404 (never a gate-side information leak).
		if c, ok := svc.Get(id); ok && int64(c.Amount) >= gate.thresholdKobo() {
			if !requireClaimPairing(w, r, gate, aud, actor, liveness.ActionTypeClaimInstructPayment, id, in.LivenessTicket) {
				return
			}
		}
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
			case errors.Is(err, benefit.ErrPenComApprovalRequired):
				// Wave 9 (G4 follow-up): en-bloc (depleted-RSA) payout —
				// not delegated; a staff-recorded PenCom approval must
				// clear the gate first.
				appx.Err(w, 409, "PENCOM_APPROVAL_REQUIRED", err)
			case errors.Is(err, benefit.ErrPenComDualControl):
				appx.Err(w, 403, "PENCOM_DUAL_CONTROL", err)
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

	// Wave 9 (G4 follow-up): record PenCom's decision on a depleted-RSA
	// (en-bloc) GENERAL benefit claim — the payout-instruction gate opens
	// only after a staff-recorded approval. Mirrors the death-claim
	// pattern: reference + decision date, dual control (recorder !=
	// internal approver), fail-closed (the claim stays APPROVED and
	// un-payable until this clears).
	mux.HandleFunc("POST /v1/claims/{id}/pencom-decision", func(w http.ResponseWriter, r *http.Request) {
		recorder, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			PenComRef string `json:"pencom_ref"`
			Approved  bool   `json:"approved"`
			DecidedAt string `json:"decided_at"` // RFC3339; default now
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if strings.TrimSpace(in.PenComRef) == "" {
			appx.Err(w, 400, "PENCOM_REF_REQUIRED", errS("pencom_ref is required"))
			return
		}
		decidedAt := time.Now().UTC()
		if in.DecidedAt != "" {
			ts, err := time.Parse(time.RFC3339, in.DecidedAt)
			if err != nil {
				appx.Err(w, 400, "BAD_REQUEST", errS("decided_at must be RFC3339"))
				return
			}
			decidedAt = ts.UTC()
		}
		tenant := appx.TenantOf(r)
		id := appx.Path(r, "id")
		c, err := svc.RecordPenComDecision(id, in.PenComRef, in.Approved, decidedAt, recorder)
		switch {
		case errors.Is(err, benefit.ErrNotFound):
			appx.Err(w, 404, "NOT_FOUND", err)
			return
		case errors.Is(err, benefit.ErrPenComDualControl):
			appx.Err(w, 403, "PENCOM_DUAL_CONTROL", err)
			return
		case errors.Is(err, benefit.ErrPenComRefRequired):
			appx.Err(w, 400, "PENCOM_REF_REQUIRED", err)
			return
		case err != nil:
			appx.Err(w, 409, "PENCOM_BAD_STATE", err)
			return
		}
		action := "claim.pencom_approved"
		if !in.Approved {
			action = "claim.pencom_rejected"
		}
		aud.Append(audit.Record{TenantID: tenant, Actor: recorder, Action: action, EntityType: "claim", EntityID: id, After: c})
		status := "PENCOM_APPROVED"
		if !in.Approved {
			status = "PENCOM_REJECTED"
		}
		appx.JSON(w, 200, map[string]any{
			"claim": c,
			"payout": map[string]string{
				"status": status,
				"next":   "POST /v1/claims/{id}/instruct-payment",
			},
		})
	})

	mux.HandleFunc("POST /v1/claims/{id}/confirm-paid", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			PaymentRef     string `json:"payment_ref"`
			Evidence       string `json:"evidence"`
			LivenessTicket string `json:"liveness_ticket"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		id := appx.Path(r, "id")
		// Wave 20 pairing rollout (MoveMoney): confirming a claim paid
		// settles the payout clearing account — money movement gated by
		// the same kobo threshold as instruct-payment, with the ticket
		// bound to action_type claim.confirm_paid, action_ref = claim id.
		if c, ok := svc.Get(id); ok && int64(c.Amount) >= gate.thresholdKobo() {
			if !requireClaimPairing(w, r, gate, aud, actor, liveness.ActionTypeClaimConfirmPaid, id, in.LivenessTicket) {
				return
			}
		}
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
	// Staff work queue: every claim for the caller's tenant, newest first.
	mux.HandleFunc("GET /v1/claims", func(w http.ResponseWriter, r *http.Request) {
		if !requireStaff(w, r) {
			return
		}
		appx.JSON(w, 200, map[string]any{"claims": svc.List(appx.TenantOf(r))})
	})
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
		// Wave 8 (G4): death-benefit applications are NOT delegated under
		// the PenCom circular (PRA 2014 s.8(2)) — a claim under the
		// post-delegation regime stops here at internal approval until the
		// PenCom stage clears. Payout-instruction before a recorded
		// PENCOM_APPROVED decision is rejected with a clear 409.
		if c.PenComRequired && !c.Payable() {
			aud.Append(audit.Record{TenantID: tenant, Actor: approver, Action: "death_claim.approved", EntityType: "death_claim", EntityID: id, After: c})
			code := 200
			if err != nil { // retry of an already-approved, PenCom-blocked claim
				code = 409
			}
			appx.JSON(w, code, map[string]any{
				"claim": c,
				"payout": map[string]any{
					"status": "PENCOM_APPROVAL_REQUIRED",
					"next":   "POST /v1/death-claims/{id}/pencom-submit then /pencom-decision",
				},
			})
			return
		}
		// Legacy (pre-delegation) claims and PenCom-cleared claims pay out
		// through the standard benefit clearing path.
		bc, paid := payoutDeathClaim(w, r, svc, lg, dth, tenant, id, in.CustodianRef)
		if !paid {
			return
		}
		c, _ = dth.Get(tenant, id)
		aud.Append(audit.Record{TenantID: tenant, Actor: approver, Action: "death_claim.payout_instructed", EntityType: "death_claim", EntityID: id, After: c})
		appx.JSON(w, 200, map[string]any{
			"claim": c,
			"payout": map[string]string{
				"benefit_claim_id": bc.ID, "ledger_entry_id": bc.LedgerEntryID,
				"status": "PAYMENT_INSTRUCTED",
			},
		})
	})

	// Wave 8 (G4/G2): lodge the PRA 2014 s.8(2) approval application with
	// PenCom through the unified PenCas channel. Fail-closed: when PenCas
	// is unconfigured the route answers 503 RAIL_UNCONFIGURED and the claim
	// stays blocked pre-payout (never a mock submission).
	mux.HandleFunc("POST /v1/death-claims/{id}/pencom-submit", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := staffActor(w, r)
		if !ok {
			return
		}
		tenant := appx.TenantOf(r)
		id := appx.Path(r, "id")
		c, ok := dth.Get(tenant, id)
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errS("death claim not found"))
			return
		}
		if cas == nil || !cas.Configured() {
			appx.Err(w, 503, "RAIL_UNCONFIGURED", errS("PenCas channel unconfigured (set PENCAS_URL/PENCAS_KEY[/PENCAS_PFA_CODE]) — PenCom submission blocked, claim remains unpaid"))
			return
		}
		// Depleted-RSA detection (PRA s.8(2) en-bloc rule): flag whether the
		// payout would exhaust the RSA so the PenCom application says so.
		if n, rerr := lg.Restore(r.Context(), tenant); rerr != nil {
			log.Printf("benefit: ledger restore: %v", rerr)
		} else if n > 0 {
			log.Printf("benefit: ledger restore: merged %d durable entries", n)
		}
		depleted := death.RequiresPenComApproval(c.AmountKobo, lg.Balance(benefit.RSAAccount(c.RSA)))
		if _, err := dth.FlagDepletedRSA(tenant, id, depleted); err != nil {
			appx.Err(w, 422, "SUBMIT_FAILED", err)
			return
		}
		receipt, err := cas.SubmitDeathBenefitApproval(r.Context(), pencomrails.DeathBenefitApplication{
			ClaimID:      c.ID,
			PIN:          c.RSA,
			DeceasedName: c.DeceasedName,
			DocType:      docTypeName(c.DocType),
			NOKID:        c.NOKID,
			AmountKobo:   int64(c.AmountKobo),
			DepletedRSA:  depleted,
		})
		if err != nil {
			appx.Err(w, 502, "RAIL_SUBMISSION_FAILED", err)
			return
		}
		c, err = dth.SubmitPenCom(tenant, id, receipt.ReceiptID)
		switch {
		case errors.Is(err, death.ErrNotFound):
			appx.Err(w, 404, "NOT_FOUND", err)
			return
		case err != nil:
			appx.Err(w, 409, "PENCOM_BAD_STATE", err)
			return
		}
		aud.Append(audit.Record{TenantID: tenant, Actor: actor, Action: "death_claim.pencom_submitted", EntityType: "death_claim", EntityID: id, After: c})
		appx.JSON(w, 200, map[string]any{"claim": c, "pencom_receipt": receipt})
	})

	// Wave 8 (G4): record PenCom's decision on the submitted application.
	// Dual control: the recorder must differ from the internal approver.
	// An approval is the final authorization gate — it executes the payout
	// inline; a rejection is terminal.
	mux.HandleFunc("POST /v1/death-claims/{id}/pencom-decision", func(w http.ResponseWriter, r *http.Request) {
		recorder, ok := staffActor(w, r)
		if !ok {
			return
		}
		var in struct {
			PenComRef    string `json:"pencom_ref"`
			Approved     bool   `json:"approved"`
			DecidedAt    string `json:"decided_at"` // RFC3339; default now
			CustodianRef string `json:"custodian_ref"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if strings.TrimSpace(in.PenComRef) == "" {
			appx.Err(w, 400, "PENCOM_REF_REQUIRED", errS("pencom_ref is required"))
			return
		}
		decidedAt := time.Now().UTC()
		if in.DecidedAt != "" {
			ts, err := time.Parse(time.RFC3339, in.DecidedAt)
			if err != nil {
				appx.Err(w, 400, "BAD_REQUEST", errS("decided_at must be RFC3339"))
				return
			}
			decidedAt = ts.UTC()
		}
		tenant := appx.TenantOf(r)
		id := appx.Path(r, "id")
		c, err := dth.RecordPenComDecision(tenant, id, in.PenComRef, in.Approved, decidedAt, recorder)
		switch {
		case errors.Is(err, death.ErrNotFound):
			appx.Err(w, 404, "NOT_FOUND", err)
			return
		case errors.Is(err, death.ErrPenComDualControl):
			appx.Err(w, 403, "PENCOM_DUAL_CONTROL", err)
			return
		case err != nil:
			appx.Err(w, 409, "PENCOM_BAD_STATE", err)
			return
		}
		if !in.Approved {
			aud.Append(audit.Record{TenantID: tenant, Actor: recorder, Action: "death_claim.pencom_rejected", EntityType: "death_claim", EntityID: id, After: c})
			appx.JSON(w, 200, map[string]any{"claim": c, "payout": map[string]string{"status": "PENCOM_REJECTED"}})
			return
		}
		// PenCom approval is the payout gate (PRA s.8(2)): execute the
		// payout through the standard benefit clearing path.
		bc, paid := payoutDeathClaim(w, r, svc, lg, dth, tenant, id, in.CustodianRef)
		if !paid {
			return
		}
		c, _ = dth.Get(tenant, id)
		aud.Append(audit.Record{TenantID: tenant, Actor: recorder, Action: "death_claim.pencom_approved", EntityType: "death_claim", EntityID: id, After: c})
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

// payoutDeathClaim executes the INT-05 payout for a PenCom-cleared (or
// pre-delegation legacy) death claim: the deceased member's RSA is debited
// via the shared ledger through the standard benefit clearing path. On
// failure it writes the error response and returns paid=false; the claim
// keeps its state so staff can retry (exactly-once via RecordPayout).
func payoutDeathClaim(w http.ResponseWriter, r *http.Request, svc *benefit.Service, lg *ledger.Ledger, dth *death.Engine, tenant, id, custodianRef string) (*benefit.Claim, bool) {
	c, ok := dth.Get(tenant, id)
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("death claim not found"))
		return nil, false
	}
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
		return nil, false
	}
	if _, err := svc.Decide(bc.ID, c.ApprovedBy, true, "death claim "+c.ID+" approved"); err != nil {
		appx.Err(w, 422, "PAYOUT_FAILED", err)
		return nil, false
	}
	if err := svc.InstructPayment(bc.ID, custodianRef); err != nil {
		switch {
		case errors.Is(err, benefit.ErrInsufficientBalance):
			appx.Err(w, 422, "INSUFFICIENT_BALANCE", err)
		case errors.Is(err, benefit.ErrBadState):
			appx.Err(w, 409, "BAD_STATE", err)
		default:
			appx.Err(w, 422, "PAYOUT_FAILED", err)
		}
		return nil, false
	}
	if _, err := dth.RecordPayout(tenant, id, bc.ID, bc.LedgerEntryID); err != nil {
		switch {
		case errors.Is(err, death.ErrPenComApprovalRequired):
			appx.Err(w, 409, "PENCOM_APPROVAL_REQUIRED", err)
		default:
			appx.Err(w, 422, "PAYOUT_FAILED", err)
		}
		return nil, false
	}
	return bc, true
}

// docTypeName maps the domain DocType onto the wire name used on the
// PenCom (PenCas) s.8(2) application.
func docTypeName(dt death.DocType) string {
	if dt == death.LetterOfAdmin {
		return "LETTER_OF_ADMIN"
	}
	return "WILL_PROBATE"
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

// member-svc: production-hardened member service (Tranche 8) wiring the
// domain packages behind the httpsrv layer: KYC-gated onboarding
// (kyc.VerifyNIN/ValidateBVN), ledger balances, contribution CSV upload
// (contribution.ParseCSV → recon.Engine → ledger post), and the
// reconciliation exception queue. In-memory stores behind the same
// interfaces as the other services.
package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/aml"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/branch"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/claimsfast"
	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/crm"
	// --- Wave 13 Track C: NDPA + VAPT ---
	"github.com/munisp/pfaengine/internal/dapr"
	"github.com/munisp/pfaengine/internal/dataprotection"
	// --- end Wave 13 Track C ---
	"github.com/munisp/pfaengine/internal/diaspora"
	"github.com/munisp/pfaengine/internal/disclosure"
	"github.com/munisp/pfaengine/internal/docslib"
	"github.com/munisp/pfaengine/internal/docupload"
	"github.com/munisp/pfaengine/internal/ekyc"
	"github.com/munisp/pfaengine/internal/embedded"
	"github.com/munisp/pfaengine/internal/escalation"
	"github.com/munisp/pfaengine/internal/esg"
	// --- Wave 13 Track A: e-sign ---
	"github.com/munisp/pfaengine/internal/esign"
	// --- end Wave 13 Track A: e-sign ---
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/fcy"
	"github.com/munisp/pfaengine/internal/fraud"
	"github.com/munisp/pfaengine/internal/funds"
	"github.com/munisp/pfaengine/internal/geo"
	"github.com/munisp/pfaengine/internal/glidepath"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/i18n"
	"github.com/munisp/pfaengine/internal/invmandate"
	// --- Wave 15 Track C: ISPO ---
	"github.com/munisp/pfaengine/internal/ispo"
	// --- end Wave 15 Track C: ISPO ---
	"github.com/munisp/pfaengine/internal/kyb"
	"github.com/munisp/pfaengine/internal/kyc"
	"github.com/munisp/pfaengine/internal/kyctrig"
	"github.com/munisp/pfaengine/internal/ledger"
	// --- Wave 16 Track B: ledger backend switch + TB gate (AC-05) ---
	"github.com/munisp/pfaengine/internal/ledgerparity"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/tbledger"
	// --- end Wave 16 Track B ---
	"github.com/munisp/pfaengine/internal/literacy"
	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/micropension"
	// --- Wave 13 Track E: migration + benefits SLA ---
	"github.com/munisp/pfaengine/internal/migration"
	// --- end Wave 13 Track E ---
	// --- Wave 18: Mojaloop DFSP connector ---
	"github.com/munisp/pfaengine/internal/mojaloop"
	// --- end Wave 18 ---
	"github.com/munisp/pfaengine/internal/mlscore"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/mortgage"
	"github.com/munisp/pfaengine/internal/mpg"
	"github.com/munisp/pfaengine/internal/news"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/onboarding"
	"github.com/munisp/pfaengine/internal/partners"
	"github.com/munisp/pfaengine/internal/payroll"
	"github.com/munisp/pfaengine/internal/pencare"
	"github.com/munisp/pfaengine/internal/pencomrails"
	"github.com/munisp/pfaengine/internal/permify"
	"github.com/munisp/pfaengine/internal/persist"
	"github.com/munisp/pfaengine/internal/prefs"
	"github.com/munisp/pfaengine/internal/pricing"
	"github.com/munisp/pfaengine/internal/readiness"
	"github.com/munisp/pfaengine/internal/recon"
	"github.com/munisp/pfaengine/internal/regfile"
	"github.com/munisp/pfaengine/internal/retiree"
	"github.com/munisp/pfaengine/internal/roundup"
	"github.com/munisp/pfaengine/internal/statement"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/stream"
	"github.com/munisp/pfaengine/internal/succession"
	"github.com/munisp/pfaengine/internal/tbexport"
	"github.com/munisp/pfaengine/internal/tenancy"
	"github.com/munisp/pfaengine/internal/vendors"
)

// deps bundles the domain stores the handlers operate on.
type deps struct {
	// Member sign-in accounts (signup.go): identity client, public sign-up
	// limiter and the tenant public sign-ups join.
	logins       loginMaker
	signupLimit  *signupLimiter
	signupTenant string

	kyc     *kyc.Service
	members *member.Registry
	ledger  *ledger.Ledger
	// ledgerBackend is the Wave 16 Track B money-path backend
	// (LEDGER_BACKEND; see internal/ledgerswitch). DESIGN CHOICE: d.ledger
	// stays the concrete *ledger.Ledger because engine-specific wiring
	// (AttachRepo / AttachAccountRecorder / SetBus / Restore) and the
	// ledgerReferences ref-scans depend on it, and in dual/tigerbeetle
	// mode d.ledger IS the shadow the backend mirrors into — so reads
	// (Balance/Entries/TrialBalance/ref-scans) keep hitting the shadow
	// exactly as the switch prescribes, and only the money paths
	// (Post/OpenAccount) route through d.moneyLedger(). Wave 19 closed
	// the known dual-mode bypass: recon.AttachLedger and ispo.SetLedger
	// now take the ledgerswitch.Backend (wired with d.moneyLedger()), so
	// their postings hit the primary instead of landing shadow-only.
	// Minimal call-site churn; tests that build deps with only the engine
	// keep working via the PostgresBackend fallback.
	ledgerBackend ledgerswitch.Backend
	recon         *recon.Engine
	audit         *audit.Store
	authn         *authn.Service
	// devMode is the AUTH_DEV_MODE bridge: when true, requests without a
	// bearer token get claims reified from the legacy identity headers
	// (local dev/tests/e2e only; strict mode is the default).
	devMode bool
	// authz is the staff-authorization seam (Wave: Permify adoption,
	// internal/permify, docs/PERMIFY.md). authzMode is one of
	// "inprocess" (PERMIFY_URL unset: current behavior, middleware is a
	// passthrough), "shadow" (decisions computed and logged, never
	// enforced), "enforce" (decisions live; approval/settle/move-money
	// classes fail CLOSED when the policy plane is unreachable).
	authz     permify.Authorizer
	authzMode string
	// syncer performs the Wave 21 live relationship writes: the
	// maker-checker `creator` relation at approval-resource creation
	// (best-effort-with-audit; nil/no-op when PERMIFY_URL is unset).
	syncer   *permify.Syncer
	retirees *retiree.Register
	prefs    *prefs.PersistentStore
	alive    *aliveTracker
	// onb is the unified onboarding case store (FR-520); onbPayloads holds
	// the per-case submission payloads the step handlers and activation
	// hooks need, and micro holds the micro-pension accounts opened for
	// MICRO_MEMBER cases.
	onb         *onboarding.PersistentStore
	onbMu       sync.Mutex
	onbPayloads map[string]onboardPayload
	microMu     sync.Mutex
	micro       map[string]*micropension.Account
	// --- Wave 13 Track B: PPP + child RSA ---
	// microSplitPct is the PPP contingent split override from
	// PPP_CONTINGENT_PCT (nil = engine default 50; see the 40/60-vs-50/50
	// gazette conflict note on micropension.ContingentPct — ops must
	// confirm). microRepo persists the 24h contingent-withdrawal payout
	// SLA rows (nil unless DATABASE_URL is set). microAcctRepo persists
	// the whole PPP account row (Wave 20 Track A; nil unless DATABASE_URL
	// is set) — write-through on account mutation, DB-wins boot restore.
	microSplitPct *int
	microRepo     *store.MicropensionRepo
	microAcctRepo micropension.MicroRepo
	// deviceRepo is the Wave 26 member_device registry (0042): the
	// OPTIONAL opaque device id captured on the member-facing money
	// routes (X-Device-ID / device_id body field, fail-open — see
	// device.go). Nil unless DATABASE_URL is set.
	deviceRepo *store.DeviceRepo
	// Tranche 15a: MPG (₦52,500 minimum pension guarantee, PRA s.84) +
	// PPF contribution ledger. mpgRepo is nil unless DATABASE_URL is set;
	// mpgAssess caches assessments for the in-memory read path.
	mpgEngine *mpg.Engine
	mpgRepo   *store.MPGRepo
	mpgMu     sync.Mutex
	mpgAssess []mpg.Assessment
	// Tranche 16a: PenCare retiree-healthcare registry (eligibility tied
	// to the MPG floor; cards, premiums, fund ledger).
	pencare     *pencare.Engine
	pencareRepo *store.PenCareRepo
	// Tranche 16b: infrastructure-investment mandate registry
	// (FSD Africa $750m platform use case).
	invmandate     *invmandate.Engine
	invmandateRepo *store.InvMandateRepo
	// --- Wave 15 Track C: ISPO ---
	// ispo is the Irrevocable Standing Payment Order register + monthly
	// deduction schedule (internal/ispo): staff-registered standing
	// orders (one ACTIVE per employer), the daily generation job,
	// ledger-posted executions, shortfall flagging and the dual-
	// controlled waiver. ispoRepo is its Postgres write-through AND the
	// SCHEDULE_LINKED PayrollSource (nil unless DATABASE_URL is set).
	ispo     *ispo.Engine
	ispoRepo *store.ISPORepo
	// --- end Wave 15 Track C: ISPO ---
	// Tranche 17: 15-innovation engines (in-memory cores; persisted
	// domains write through to innovateRepo when DATABASE_URL is set).
	escalation *escalation.Engine
	roundup    *roundup.Engine
	glidepath  *glidepath.Engine
	literacy   *literacy.Engine
	mortgage   *mortgage.Engine
	claimsfast *claimsfast.Engine
	// Wave 27: AC-05 dual-control-export — TigerBeetle evidence export
	// requires two distinct staff actors (routes in jobs_tbexport.go;
	// durable via the shared snapRepo like every pending-state engine).
	tbexport   *tbexport.Engine
	succession *succession.Engine
	fraud      *fraud.Engine
	readiness  *readiness.Engine
	diaspora   *diaspora.Engine
	// Wave 7: Fund VII FCY (USD) accounts + BR-22 returns (docs/FCY.md).
	fcy      *fcy.Engine
	agents   *agents.Engine
	embedded *embedded.Engine
	// Gap 10: tenant-facing pricing catalog/plan assignment and the
	// organizational partner network (banks/telcos/fintechs/aggregators).
	pricing      *pricing.Engine
	partners     *partners.Engine
	regfile      *regfile.Engine
	esg          *esg.Engine
	innovateRepo *store.InnovateRepo
	// Wave 10 (Track A): durable APA KPI state (activity log,
	// assessments, commission kind); nil unless DATABASE_URL is set.
	agentRepo *store.AgentRepo
	// ml is the FraudFusion inference client (nil when ML_SCORE_URL unset —
	// fail-closed to the rules engine).
	ml *mlscore.Client
	// Tranche 20: unified case management engine + CRM layer. caseRepo is
	// nil unless DATABASE_URL is set; the casemgmt engine write-through
	// persists every mutation and rehydrates on boot.
	cases    *casemgmt.Engine
	crm      *crm.Engine
	caseRepo *store.CaseRepo
	// Gap-5 persistence: generic JSONB snapshot repo (nil unless DATABASE_URL
	// set). Every stateful engine writes through and rehydrates on boot.
	snapRepo *store.SnapshotRepo
	// Tranche 21: PenCom-parity regulatory surface.
	docslib   *docslib.Library
	docupload *docupload.Engine
	// Gap 7: document blob storage (nil when S3 is not configured AND
	// BLOB_REQUIRED=true semantics are handled at boot — blob.go handlers
	// fail closed with 503 BLOB_UNCONFIGURED on a nil store).
	blob blobstore.Store
	// Gap 9: liveness engine (wired by the liveness feature; see
	// cmd/member-svc/liveness.go).
	liveness *liveness.Engine
	// Wave 20 (Track B): liveness action-PAIRING for high-assurance flows
	// (challenge bound to action_type+action_ref; single-use HMAC ticket
	// unlocks exactly that action — see internal/liveness/pairing.go and
	// docs/LIVENESS.md). The pairing engine is always constructed; a nil
	// LIVENESS_PAIRING_KEY makes issue/verify fail CLOSED.
	livenessPairing *liveness.Pairing
	// livenessRequiredAboveKobo is the integer-kobo amount at or above
	// which money movement requires a pairing ticket
	// (LIVENESS_REQUIRED_ABOVE_KOBO; <=0 falls back to the ₦1m default —
	// see livenessPairingThresholdKobo).
	livenessRequiredAboveKobo int64
	branch                    *branch.Engine
	disclosure                *disclosure.Registry
	news                      *news.Engine
	funds                     *funds.Registry
	tenants                   *tenancy.Registry
	// Tranche 22: next-generation eKYC/KYB. ekycIntel is the fail-closed
	// client for the kyc-service sidecar (KYC_SERVICE_URL; nil-safe when
	// unset — sessions then route to manual review).
	ekyc      *ekyc.Engine
	ekycIntel ekyc.DocIntel
	kyb       *kyb.Engine
	aml       *aml.Service
	// Wave 30 (Track B): KYC/KYB event-trigger framework (internal/kyctrig,
	// docs/KYC-EVENTS.md). Business events auto-open the right verification
	// workflow; durable via snapRepo like the sibling engines.
	kyctrig *kyctrig.Engine
	// Gap 3/4: payroll + PenCom rails (nil when env not configured — the
	// handlers fail closed with 503 RAIL_UNCONFIGURED).
	erpnext      *payroll.ERPNextClient
	pencap       *pencomrails.PENCAPClient
	rts          *pencomrails.RTSHub
	pssp         *pencomrails.PSSPClient
	payMu        sync.Mutex
	paySchedules map[string]payroll.Schedule
	// Geospatial engine: PostGIS-backed when DATABASE_URL is set, in-memory
	// haversine otherwise. Wraps the branch registry. geocoder is the
	// Nominatim-compatible address→coordinate client (GEOCODE_URL; nil =
	// disabled); the routing seam (ROUTING_URL) hangs off the geo engine.
	geo      *geo.Engine
	geocoder *geo.Geocoder
	// Wave-3 scheduler jobs: idempotency ledger for batch statement
	// generation, keyed tenant|member|period (durable artifact is the
	// blobstore PDF when a store is configured).
	stmtJobsMu sync.Mutex
	stmtJobs   map[string]bool
	// stmtSecret signs statement verification codes.
	stmtSecret []byte
	// Wave 10 (Track B): templated-notification service the retiree
	// awareness-campaign route dispatches through (FR-503/INT-07); nil
	// only in tests that never exercise the campaign — the route fails
	// closed with 503 NOTIFY_UNCONFIGURED.
	notify *notify.Service
	// --- Wave 13 Track A: e-sign ---
	// Digital agreement execution (PenCom/INSP/CIR/Surv/2026/927):
	// OTP-gated signing sessions + hash-chained document freeze ledger.
	// esignRepo is nil unless DATABASE_URL is set (in-memory fallback).
	esign     *esign.Engine
	esignRepo *store.ESignRepo
	// --- end Wave 13 Track A: e-sign ---
	// --- Wave 13 Track C: NDPA + VAPT ---
	// dp is the NDPA 2023 + GAID 2025 data-protection register and the
	// PenCom Revised ICT Guidelines VAPT evidence pack
	// (internal/dataprotection); dpRepo is its Postgres write-through
	// (nil unless DATABASE_URL is set). pencas is the PenCas unified-
	// platform client for the R3 delegated functions (employer-code
	// generation, multiple-PIN + manual-NIN resolution); nil when
	// PENCAS_URL/PENCAS_KEY are unset — the routes then fail closed with
	// 503 RAIL_UNCONFIGURED like the other PenCom rails.
	dp     *dataprotection.Engine
	dpRepo *store.DPRepo
	pencas *pencomrails.PenCasClient
	// dpMu/dpFallback back the dpEngine() accessor's lazy in-memory
	// fallback for tests that build deps without the Wave-13 wiring.
	dpMu       sync.Mutex
	dpFallback *dataprotection.Engine
	// dpReminderMu/dpReminderSent de-duplicate the annual reminder job's
	// ops notifications per (tenant, kind, entity, due) per process (the
	// WORM audit mirror still records every run).
	dpReminderMu   sync.Mutex
	dpReminderSent map[string]bool
	// --- end Wave 13 Track C ---
	// --- Wave 13 Track E: migration + benefits SLA ---
	// mig is the M&A book-migration suite engine (internal/migration):
	// batches, dual-running source->platform mapping, dual-controlled RSA
	// merge decisions. migRepo is its Postgres write-through (nil unless
	// DATABASE_URL is set; in-memory fallback otherwise). The benefits
	// SLA report reads the benefit-claim snapshots via snapRepo (above).
	mig     *migration.Engine
	migRepo *store.MigrationRepo
	// migMu/migFallback back the migEngine() accessor's lazy in-memory
	// fallback for tests that build deps without the Wave-13 wiring.
	migMu       sync.Mutex
	migFallback *migration.Engine
	// --- end Wave 13 Track E ---
	// --- Wave 18: Mojaloop DFSP connector ---
	// mojaloop is the DFSP connector engine (internal/mojaloop,
	// docs/MOJALOOP.md): FSPIOP parties/quotes/transfers with
	// TigerBeetle-primary settlement via d.moneyLedger(). Constructed
	// AFTER d.ledgerBackend exists (the engine takes the backend, never
	// the concrete ledger). mojaloopRepo is its Postgres write-through
	// (nil unless DATABASE_URL is set). Tests that build deps without
	// the wiring leave mojaloop nil — the routes fail closed with 503
	// MOJALOOP_UNCONFIGURED.
	mojaloop     *mojaloop.Engine
	mojaloopRepo *store.MojaloopRepo
	// --- end Wave 18 ---
}

func mlClientFromEnv() *mlscore.Client {
	if u := httpsrv.Getenv("ML_SCORE_URL", ""); u != "" {
		return mlscore.New(u)
	}
	return nil
}

func main() {
	// Auth-hardening: strict mode is the default. AUTH_DEV_MODE=true restores
	// the legacy header-trust flow for local dev/tests/e2e and keeps the dev
	// secret defaults — with a loud warning, never for production.
	devMode := httpsrv.DevModeEnabled()
	if devMode {
		log.Printf("member-svc: WARNING AUTH_DEV_MODE=true — client identity headers are trusted; NEVER use in production")
	}
	// Fail-closed secrets: boot aborts in strict mode when any is unset.
	signingSecret, err := httpsrv.SecretFromEnv("SIGNING_SECRET", "dev-signing-secret-0123456789", devMode)
	if err != nil {
		log.Fatalf("member-svc: %v", err)
	}
	salt, err := httpsrv.SecretFromEnv("KYC_HASH_SALT", "dev-salt-change-me", devMode)
	if err != nil {
		log.Fatalf("member-svc: %v", err)
	}
	stmtSecret, err := httpsrv.SecretFromEnv("STATEMENT_SIGNING_SECRET", "dev-statement-signing-secret", devMode)
	if err != nil {
		log.Fatalf("member-svc: %v", err)
	}
	aud := audit.NewStore()
	// Tranche 14 (durable persistence): when DATABASE_URL is set,
	// onboarding cases and member preferences write through to Postgres
	// (internal/store repos behind the onboarding.Repo / prefs.Repo
	// interfaces); otherwise both stores run purely in-memory (previous
	// behaviour).
	var onbRepo onboarding.Repo
	var prefsRepo prefs.Repo
	var mpgRepo *store.MPGRepo
	var pencareRepo *store.PenCareRepo
	var invmandateRepo *store.InvMandateRepo
	var innovateRepo *store.InnovateRepo
	var agentRepo *store.AgentRepo
	var caseRepo *store.CaseRepo
	var snapRepo *store.SnapshotRepo
	// --- Wave 13 Track C: NDPA + VAPT ---
	var dpRepo *store.DPRepo
	// --- end Wave 13 Track C ---
	var ledgerRepo *store.LedgerRepo
	var ledgerAcctRepo *store.LedgerAccountRepo
	var memberRepo *store.MemberRepo
	var instantRepo *store.InstantRepo
	// --- Wave 13 Track B: PPP + child RSA ---
	var microRepo *store.MicropensionRepo
	// Wave 26: member_device registry (0042, ML-A5-H9 §6 device capture).
	var deviceRepo *store.DeviceRepo
	// --- end Wave 13 Track B ---
	// --- Wave 20 Track A: durable PPP account registry ---
	var microAcctRepo micropension.MicroRepo
	// --- end Wave 20 Track A ---
	// --- Wave 13 Track E: migration + benefits SLA ---
	var migRepo *store.MigrationRepo
	// --- end Wave 13 Track E ---
	var geoDB *store.DB
	var authStore authn.AccountStore = authn.NewMemStore()
	if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("member-svc: DATABASE_URL set but store.Open failed: %v", err)
		}
		defer db.Close()
		geoDB = db
		// Auth-hardening: accounts persist to Postgres (auth_account) so
		// identities survive restarts; boot fails closed when the table is
		// unreachable (migration 0012_auth.sql must have run).
		pgAuth, err := authn.OpenPGStore(context.Background(), dsn)
		if err != nil {
			log.Fatalf("member-svc: DATABASE_URL set but auth store open failed: %v", err)
		}
		defer pgAuth.Close()
		authStore = pgAuth
		log.Printf("member-svc: auth accounts persist to Postgres (auth_account)")
		onbRepo = store.NewOnboardingRepo(db)
		prefsRepo = store.NewPrefsRepo(db)
		mpgRepo = store.NewMPGRepo(db)
		pencareRepo = store.NewPenCareRepo(db)
		invmandateRepo = store.NewInvMandateRepo(db)
		innovateRepo = store.NewInnovateRepo(db)
		agentRepo = store.NewAgentRepo(db)
		caseRepo = store.NewCaseRepo(db)
		snapRepo = store.NewSnapshotRepo(db)
		// --- Wave 13 Track C: NDPA + VAPT ---
		dpRepo = store.NewDPRepo(db)
		// --- end Wave 13 Track C ---
		// --- Wave 13 Track E: migration + benefits SLA ---
		migRepo = store.NewMigrationRepo(db)
		// --- end Wave 13 Track E ---
		ledgerRepo = store.NewLedgerRepo(db)
		ledgerAcctRepo = store.NewLedgerAccountRepo(db)
		memberRepo = store.NewMemberRepo(db)
		instantRepo = store.NewInstantRepo(db)
		// --- Wave 13 Track B: PPP + child RSA ---
		microRepo = store.NewMicropensionRepo(db)
		deviceRepo = store.NewDeviceRepo(db) // Wave 26: member_device registry (0042)
		// --- end Wave 13 Track B ---
		// --- Wave 20 Track A: durable PPP account registry ---
		microAcctRepo = store.NewMicroRepo(db)
		// --- end Wave 20 Track A ---
		// Wave 6: audit hash chain writes through to the durable WORM
		// audit_event table (fork-safe per-tenant serialization).
		audit.OnError = func(err error) { log.Printf("member-svc: audit write-through: %v", err) }
		aud.AttachRepo(store.NewAuditRepo(db))
		persist.OnError = func(err error) { log.Printf("member-svc: snapshot persist: %v", err) }
		log.Printf("member-svc: DATABASE_URL set — onboarding + prefs + mpg + pencare + invmandate + innovations + casemgmt + engine snapshots persist to Postgres")
	}
	// --- Wave 13 Track B: PPP + child RSA ---
	// PPP contingent/retirement split (REGULATORY CONFLICT, Oct 2026): a
	// law-firm summary of the Sep-2025 PPP Guidelines gives 50/50
	// (implemented Wave 8, still the default), while PenCom officials
	// describe 40/60 — the gazette is unverified and OPS MUST CONFIRM the
	// ratio before go-live. PPP_CONTINGENT_PCT (0–100) overrides the
	// contingent share for every PPP account opened from here on;
	// retirement is always the exact remainder. An out-of-range value
	// fails safe to the default with a loud warning.
	microSplitPct := pppContingentPctFromEnv()
	if microSplitPct != nil {
		log.Printf("member-svc: PPP contingent split override active: %d%% contingent / %d%% retirement (PPP_CONTINGENT_PCT; 40/60-vs-50/50 gazette conflict — ops must confirm)", *microSplitPct, 100-*microSplitPct)
	} else {
		log.Printf("member-svc: PPP contingent split at default: %d%% contingent / %d%% retirement (set PPP_CONTINGENT_PCT to override; 40/60-vs-50/50 gazette conflict — ops must confirm)", micropension.ContingentPct, micropension.RetirementPct)
	}
	mpgEngine := mpg.NewEngine()
	literacyEngine := literacy.NewEngine() // Seed() runs after sink attach/restore
	caseEngine := casemgmt.New(caseRepo)
	// Gap-2: vendor selection is env-configurable. When SMILE_ID_* or
	// DOJAH_* credentials are present the live adapters are used; otherwise
	// the mock providers keep dev/test flows working.
	ven := vendors.FromEnv()
	for _, w := range ven.Warnings {
		log.Printf("member-svc: vendor config: %s", w)
	}
	kycProviders := ven.KYCProviders()
	if len(kycProviders) == 0 {
		kycProviders = []kyc.Provider{
			kyc.MockProvider{ProviderName: "mock-nimc"},
			kyc.MockProvider{ProviderName: "mock-dojah"},
		}
		log.Printf("member-svc: no KYC vendor credentials — mock providers active (set SMILE_ID_* or DOJAH_* for live)")
	} else {
		log.Printf("member-svc: live vendors: %s", strings.Join(ven.Summary(), ", "))
	}
	d := &deps{
		logins:       newIdentityLogins(),
		signupLimit:  newSignupLimiter(),
		signupTenant: httpsrv.Getenv("DEFAULT_TENANT", "demo"),
		kyc:          kyc.NewService(salt, kycProviders...),
		members:      member.NewRegistry(),
		ledger:       ledger.New(),
		recon:        recon.NewEngine(),
		audit:        aud,
		authn:        authn.NewServiceWithStore(signingSecret, authStore),
		devMode:      devMode,
		retirees:     retiree.NewRegister(),
		prefs:        prefs.NewPersistentStore(prefs.NewStore(), prefsRepo),
		alive:        newAliveTracker(),
		onb:          onboarding.NewPersistentStore(onboarding.NewStore(aud), onbRepo),
		onbPayloads:  map[string]onboardPayload{},
		micro:        map[string]*micropension.Account{},
		// --- Wave 13 Track B: PPP + child RSA ---
		microSplitPct: microSplitPct,
		microRepo:     microRepo,
		// Wave 26: member_device registry (0042).
		deviceRepo: deviceRepo,
		// --- Wave 20 Track A: durable PPP account registry ---
		microAcctRepo:  microAcctRepo,
		mpgEngine:      mpgEngine,
		mpgRepo:        mpgRepo,
		pencare:        pencare.NewEngine(mpgEngine.Floor().Minimum),
		pencareRepo:    pencareRepo,
		invmandate:     invmandate.NewEngine(),
		invmandateRepo: invmandateRepo,
		escalation:     escalation.NewEngine(),
		roundup:        roundup.NewEngine(),
		glidepath:      glidepath.NewEngine(),
		literacy:       literacyEngine,
		mortgage:       mortgage.NewEngine(),
		claimsfast:     claimsfast.NewEngine(),
		tbexport:       tbexport.NewEngine(),
		succession:     succession.NewEngine(365 * 24 * time.Hour),
		fraud:          fraud.NewEngine(),
		readiness:      readiness.NewEngine(),
		diaspora:       diaspora.NewEngine(),
		fcy:            fcy.NewEngine(),
		agents:         agents.NewEngine(),
		embedded:       embedded.NewEngine(),
		pricing:        pricing.NewEngine(),
		partners:       partners.NewEngine(),
		regfile:        regfile.NewEngine(),
		esg:            esg.NewEngine(),
		innovateRepo:   innovateRepo,
		agentRepo:      agentRepo,
		notify:         notifyServiceFromEnv(),
		stmtSecret:     []byte(stmtSecret),
		ml:             mlClientFromEnv(),
		cases:          caseEngine,
		caseRepo:       caseRepo,
	}
	d.crm = crm.New(caseEngine, d.memberFacts)

	// --- Wave 13 Track C: NDPA + VAPT ---
	// NDPA 2023 + GAID 2025 data-protection register + PenCom Revised ICT
	// Guidelines VAPT evidence pack (internal/dataprotection). Every engine
	// state change mirrors into the WORM audit chain via the audit hook;
	// the Postgres write-through + boot restore are wired below with the
	// other repo-backed engines (dpRepo is nil without DATABASE_URL).
	d.dp = dataprotection.NewEngine()
	d.dpRepo = dpRepo
	d.dp.SetAuditHook(func(ev dataprotection.AuditEvent) {
		aud.Append(audit.Record{
			TenantID: ev.TenantID, Actor: ev.Actor, Action: ev.Action,
			EntityType: ev.EntityType, EntityID: ev.EntityID, After: ev.After,
		})
	})
	// R3 PenCas delegated functions (employer-code generation,
	// multiple-PIN + manual-NIN resolution): env-configured; absent
	// credentials leave a nil client and the routes fail closed with 503
	// RAIL_UNCONFIGURED like the other PenCom rails.
	if pc, perr := pencomrails.NewPenCasFromEnv(); perr == nil {
		d.pencas = pc
		log.Printf("member-svc: pencom rails: PenCas configured (R3 delegated functions)")
	}
	// --- end Wave 13 Track C ---

	// Tranche 21/22 wiring: regulatory-surface + eKYC/KYB engines.
	d.docslib = docslib.New()
	d.docupload = docupload.New(caseEngine)
	d.branch = branch.New()
	d.disclosure = disclosure.New()
	d.news = news.New()
	d.funds = funds.NewRegistry()
	d.tenants = tenancy.NewRegistry()
	if u := httpsrv.Getenv("KYC_SERVICE_URL", ""); u != "" {
		d.ekycIntel = ekyc.NewClient(u)
	} else {
		d.ekycIntel = ekyc.NewClient("") // disabled; sessions route to manual review
		log.Printf("member-svc: KYC_SERVICE_URL unset — eKYC sessions will route to manual review (fail-closed)")
	}
	d.aml = aml.NewService()
	d.ekyc = ekyc.New(d.ekycIntel, d.kyc, caseEngine)
	d.kyb = kyb.New(d.aml, caseEngine)
	// Wave 30 (Track B): trigger engine drives eKYC/KYB/casemgmt from
	// platform events (direct hooks + bus bridge; see kyctrig.go).
	d.kyctrig = kyctrig.New(d.ekyc, d.kyb, caseEngine, d.aml)

	// Gap 9: challenge-response (active) liveness. EKYC_REQUIRE_CHALLENGE
	// closes the passive biometric path fail-closed; LIVENESS_THRESHOLD tunes
	// the verdict; SMILE_ID_* enables vendor-backed SmartSelfie verification.
	d.liveness = liveness.New(liveness.ThresholdFromEnv())
	if p := liveness.FromEnv(); p != nil {
		d.liveness.SetProvider(p)
		log.Printf("member-svc: liveness: Smile ID SmartSelfie provider configured")
	} else {
		log.Printf("member-svc: liveness: local challenge scoring (no vendor provider)")
	}
	d.ekyc.SetLiveness(d.liveness)
	d.ekyc.SetRequireChallenge(strings.EqualFold(httpsrv.Getenv("EKYC_REQUIRE_CHALLENGE", ""), "true"))

	// Wave 20 (Track B): liveness action-pairing. The engine is ALWAYS
	// constructed; when LIVENESS_PAIRING_KEY is unset every ticket issue /
	// verify fails CLOSED (enforcement call-sites answer 503), never pass.
	d.livenessPairing = liveness.NewPairing(liveness.PairingKeyFromEnv(), liveness.TicketTTLFromEnv())
	d.livenessRequiredAboveKobo = liveness.RequiredAboveKoboFromEnv()
	if len(liveness.PairingKeyFromEnv()) == 0 {
		log.Printf("member-svc: liveness: LIVENESS_PAIRING_KEY unset — pairing-enforced flows fail closed (503) until configured")
	}

	// Wave 30 (Track C): device-attestation seam (docs/LIVENESS-ATTESTATION.md).
	// ATTEST_MODE=off (default) leaves the engine untouched. report records
	// coarse verdicts and flags failures on the eKYC session; require fails
	// closed (403/503) on paired challenge verification. Provider knobs:
	// PLAY_INTEGRITY_PACKAGE / PLAY_INTEGRITY_JWKS_URL and APP_ATTEST_APP_ID
	// (+ test-only APP_ATTEST_ROOT_CA_PEM override). With no provider
	// configured, require mode answers 503 ATTESTATION_UNCONFIGURED.
	if acfg := liveness.AttestConfigFromEnv(); acfg.Mode != liveness.AttestOff {
		av := liveness.NewAttestVerifier(acfg)
		d.liveness.SetAttestation(av)
		if av.Configured() {
			log.Printf("member-svc: liveness: device attestation enabled (mode=%d providers configured)", acfg.Mode)
		} else {
			log.Printf("member-svc: liveness: device attestation mode=%d but NO provider configured (set PLAY_INTEGRITY_PACKAGE / APP_ATTEST_APP_ID) — require-mode flows fail closed (503)", acfg.Mode)
		}
	} else {
		log.Printf("member-svc: liveness: device attestation disabled (ATTEST_MODE unset/off)")
	}

	// Wave 10 (Track C): PenCom photo validation for the "I Am Alive"
	// exercise rides the PenCas channel (internal/pencomrails
	// PhotoValidator adapter on the liveness seam). Fail-closed: absent
	// PenCas credentials leave the engine's fail-closed default in place
	// (ValidatePhoto → ErrPhotoValidatorUnconfigured), never a silent pass.
	if pc, perr := pencomrails.NewPenCasFromEnv(); perr == nil {
		d.liveness.SetPhotoValidator(pencomrails.NewPhotoValidator(pc))
		log.Printf("member-svc: pencom rails: PenCas photo validator configured")
	} else {
		log.Printf("member-svc: pencom rails: PenCas not configured — photo validation fails closed (set PENCAS_URL/PENCAS_KEY)")
	}

	// Gap 3/4: payroll (ERPNext/Frappe HR) + PenCom rails (PENCAP, RTS,
	// PSSP). All env-configured; absent credentials leave nil clients and
	// the routes answer 503 RAIL_UNCONFIGURED.
	d.paySchedules = map[string]payroll.Schedule{}
	d.stmtJobs = map[string]bool{}
	if c, ok := payroll.NewERPNextFromEnv(); ok {
		d.erpnext = &c
		log.Printf("member-svc: payroll: ERPNext adapter configured (%s)", httpsrv.Getenv("ERPNEXT_BASE_URL", ""))
	} else {
		log.Printf("member-svc: payroll: ERPNext not configured (set ERPNEXT_BASE_URL/API_KEY/API_SECRET)")
	}
	if c, err := pencomrails.NewPENCAPFromEnv(); err == nil {
		d.pencap = c
		log.Printf("member-svc: pencom rails: PENCAP configured")
	}
	if c, err := pencomrails.NewRTSFromEnv(); err == nil {
		d.rts = c
		log.Printf("member-svc: pencom rails: RTS hub configured")
	}
	if c, err := pencomrails.NewPSSPFromEnv(); err == nil {
		d.pssp = c
		log.Printf("member-svc: pencom rails: PSSP configured")
	}

	// Gap 7: object storage for document blobs (MinIO dev / S3 prod).
	// Fail-closed: partial S3 config or BLOB_REQUIRED=true aborts boot;
	// unconfigured dev falls back to the filesystem store with a warning.
	bs, blobWarn, err := blobstore.FromEnv()
	if err != nil {
		log.Fatalf("member-svc: blobstore: %v", err)
	}
	d.blob = bs
	if blobWarn != "" {
		log.Printf("member-svc: %s", blobWarn)
	} else {
		log.Printf("member-svc: blobstore: S3 configured (bucket %s)", httpsrv.Getenv("S3_BUCKET", ""))
	}

	// Geospatial: PostGIS KNN when Postgres is up, in-memory haversine else.
	d.geo = geo.New(d.branch, geoDB)
	// Routing seam (optional): road distances via OSRM/BRouter when
	// ROUTING_URL is set; fails open to great-circle distances otherwise.
	d.geo.SetRouter(geo.NewRouterFromEnv())
	// Geocoding seam (optional): Nominatim-compatible address→coordinate
	// resolution when GEOCODE_URL is set; advisory only.
	d.geocoder = geo.NewGeocoderFromEnv()

	// --- Wave 13 Track A: e-sign ---
	// Digital agreement execution (R1 PenCom digitalisation circular):
	// OTP-gated signing sessions + executed-document freeze chain. The
	// wiring is self-contained: the engine takes the docupload+blobstore
	// DocumentSource adapter and the fail-closed OTP seam (routes_esign.go
	// — notify service when wired, dev mock under AUTH_DEV_MODE, nil =
	// fail-closed otherwise); persistence uses its own store.Open pool
	// (Wave-12 pattern) with a DB-wins per-tenant restore on boot.
	{
		d.esign = esign.New()
		d.esign.SetAudit(aud)
		d.esign.SetDocumentSource(esignDocumentSource{d: d})
		d.esign.SetOTPSender(d.esignOTPSender())
		// Wave 19: OTP destination resolution via the member prefs/contact
		// record — fail-closed (422 OTP_DESTINATION_UNKNOWN) when the
		// subject has no current phone and the request carries none.
		d.esign.SetPhoneResolver(esignPhoneResolver{d: d})
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			if edb, err := store.Open(context.Background(), dsn); err != nil {
				log.Printf("member-svc: esign store open failed: %v — e-sign runs in-memory", err)
			} else {
				defer edb.Close()
				d.esignRepo = store.NewESignRepo(edb)
				d.esign.AttachRepo(d.esignRepo)
				for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
					if t = strings.TrimSpace(t); t == "" {
						continue
					}
					if err := d.esign.Restore(context.Background(), t); err != nil {
						log.Printf("member-svc: esign restore %s: %v", t, err)
					}
				}
				log.Printf("member-svc: e-sign sessions + document freeze chain persist to Postgres (esign_session, document_freeze)")
			}
		} else {
			log.Printf("member-svc: DATABASE_URL unset — e-sign runs in-memory only")
		}
	}
	// --- end Wave 13 Track A: e-sign ---

	// --- Wave 15 Track C: ISPO ---
	// Irrevocable Standing Payment Order register + monthly deduction
	// schedule (internal/ispo, db/migrations/0035_ispo.sql). The wiring
	// is self-contained (Wave-12/13 pattern): the engine posts executed
	// deductions through d.ledger (Dr faac-clearing:{employer} / Cr
	// contribution-suspense:{employer}, idempotent refs), persistence
	// uses its own store.Open pool with a DB-wins per-tenant restore on
	// boot (plus lazy per-tenant restore in the handlers for tenants
	// outside the boot list), and the SCHEDULE_LINKED PayrollSource is
	// the same durable repo reading the contribution payroll tables —
	// unset without DATABASE_URL, so schedule-linked generation then
	// fails closed with data_gap deductions (expected_kobo=0), never a
	// vacuous amount.
	{
		d.ispo = ispo.NewEngine()
		if d.ledger != nil {
			// Wave 19: route execution postings through the active
			// backend (TigerBeetle-primary in dual mode), never the
			// shadow-only concrete engine.
			d.ispo.SetLedger(d.moneyLedger())
		}
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			if idb, err := store.Open(context.Background(), dsn); err != nil {
				log.Printf("member-svc: ispo store open failed: %v — ISPO runs in-memory", err)
			} else {
				defer idb.Close()
				d.ispoRepo = store.NewISPORepo(idb)
				d.ispo.AttachRepo(d.ispoRepo)
				d.ispo.SetPayroll(d.ispoRepo)
				for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
					if t = strings.TrimSpace(t); t == "" {
						continue
					}
					if err := d.ispo.Restore(context.Background(), t); err != nil {
						log.Printf("member-svc: ispo restore %s: %v", t, err)
					}
				}
				log.Printf("member-svc: ISPO register + deduction schedule persist to Postgres (ispo_instrument, ispo_deduction)")
			}
		} else {
			log.Printf("member-svc: DATABASE_URL unset — ISPO runs in-memory only (SCHEDULE_LINKED generation fails closed with data_gap)")
		}
	}
	// --- end Wave 15 Track C: ISPO ---

	// --- Wave 20 Track A: PPP account boot restore ---
	// The PPP accounts are durable (micropension_account, Wave 20 Track A
	// write-through): restore them DB-wins per tenant on boot — mirroring
	// the agents/instant repo-backed pattern — BEFORE the withdrawal
	// restore below so the durable SLA register overlays the restored
	// accounts (micropension.RestoreAccounts semantics).
	if microAcctRepo != nil {
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := d.restoreMicroAccounts(context.Background(), t); err != nil {
				log.Printf("member-svc: micropension account restore %s: %v", t, err)
			}
		}
		log.Printf("member-svc: PPP accounts persist to Postgres (micropension_account)")
	} else {
		log.Printf("member-svc: DATABASE_URL unset — PPP accounts are in-memory only (state evaporates on restart)")
	}
	// --- end Wave 20 Track A: PPP account boot restore ---

	// --- Wave 14 Track B: PPP withdrawal SLA boot restore ---
	// The PPP accounts restore above (Wave 20 Track A); the 24-hour
	// contingent-withdrawal payout SLA register is separately durable
	// (micropension_withdrawal, Wave 13 Track B write-through). Restore
	// it DB-wins per tenant on boot — mirroring the agents/instant
	// repo-backed pattern below — so the SLA report
	// (/api/v1/micropension/sla-report) survives restarts.
	if microRepo != nil {
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := d.restoreMicroWithdrawals(context.Background(), t); err != nil {
				log.Printf("member-svc: micropension withdrawal restore %s: %v", t, err)
			}
		}
	}
	// --- end Wave 14 Track B: PPP withdrawal SLA boot restore ---

	// Gap-5 persistence: attach the snapshot sink to every stateful engine
	// and rehydrate from Postgres before any seeding runs (seeders are
	// idempotent and skip codes/funds that restored state already has).
	if ledgerRepo != nil {
		d.ledger.AttachRepo(ledgerRepo)
		// Wave 5 (0017): every OpenAccount write-through lands in the
		// durable ledger_account registry.
		d.ledger.AttachAccountRecorder(ledgerAcctRepo)
		ledger.OnError = func(err error) { log.Printf("member-svc: ledger write-through: %v", err) }
		log.Printf("member-svc: ledger write-through to Postgres (single ledger authority)")
		// Wave 25 (live-found in Wave 25 temporal verification, fixed in
		// cmd/benefit first): the account registry wrote through but was
		// never read back, so a fresh process fails closed on money paths
		// (ErrNoAccount on Post → INSUFFICIENT_BALANCE) even though the
		// journal is durable. Restore the chart of accounts before serving.
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			accts, err := ledgerAcctRepo.Accounts(context.Background(), t)
			if err != nil {
				log.Printf("member-svc: ledger account restore %s: %v", t, err)
				continue
			}
			for _, a := range accts {
				if err := d.ledger.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
					log.Printf("member-svc: ledger account restore %s: %v", a.ID, err)
				}
			}
			// Replay the durable journal too: balances, statements and projections
			// read the in-memory projection, which started empty on every restart
			// (every member balance showed ₦0 although ledger_posting held it).
			n, err := d.ledger.Restore(context.Background(), t)
			if err != nil {
				log.Printf("member-svc: ledger journal restore %s: %v", t, err)
				continue
			}
			log.Printf("member-svc: ledger journal restored for %s: %d entries", t, n)
			if d.innovateRepo != nil {
				if fcs, err := d.innovateRepo.FraudCases(context.Background(), t, false); err == nil {
					ids := make([]string, len(fcs))
					for i, c := range fcs {
						ids[i] = c.ID
					}
					d.fraud.ResumeCaseSeq(ids)
				} else {
					log.Printf("member-svc: fraud case ids %s: %v", t, err)
				}
			}
		}
	} else {
		log.Printf("member-svc: DATABASE_URL unset — ledger is in-memory only (state evaporates on restart)")
	}
	// --- Wave 16 Track B: ledger backend switch + TB gate (AC-05) ---
	// LEDGER_BACKEND (default postgres) selects the money-path backend.
	// dual/tigerbeetle boots FAIL-CLOSED: the AC-05 gate evidence
	// (TB_GATE_EVIDENCE, default deploy/tb-gate-evidence.json) must show
	// all six tbgate capabilities passed, and a TigerBeetle primary engine
	// must be constructible — otherwise boot aborts before serving.
	var tbRegistry tbledger.MappingStore
	if geoDB != nil {
		tbRegistry = store.NewTBAccountMapRepo(geoDB)
	}
	backend, err := resolveLedgerBackendFromEnv(d.ledger, func() (ledgerswitch.TBEngine, error) {
		return newTBEngine(tbRegistry)
	})
	if err != nil {
		log.Fatalf("member-svc: ledger backend: %v", err)
	}
	d.ledgerBackend = backend
	ledgerswitch.OnError = func(err error) { log.Printf("member-svc: ledger shadow write-through: %v", err) }
	log.Printf("member-svc: ledger backend mode=%s primary_ok=%t shadow_lag=%d",
		backend.Status().Mode, backend.Status().PrimaryOK, backend.Status().ShadowLag)
	// Wave 32 (fund-flow atomicity): durable-write hardening.
	// 1) Background retry: a transient Postgres outage no longer strands
	//    posted entries in RAM — StartPersistRetry flushes them until the
	//    journal acknowledges them (SaveEntry is idempotent by content,
	//    so the ambiguous commit-then-error case is a clean no-op).
	// 2) LEDGER_PERSIST_MODE=fail_closed (recommended for production in
	//    postgres mode): Post fails instead of accepting money into a
	//    memory-only journal. Applied ONLY when this engine is the
	//    primary (mode=postgres) — in dual mode the PG side is the shadow
	//    and fail-open lag is its design contract (parity job is the net).
	if ledgerRepo != nil {
		persistCtx, stopPersist := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stopPersist()
		d.ledger.StartPersistRetry(persistCtx, 2*time.Second)
		if httpsrv.Getenv("LEDGER_PERSIST_MODE", "") == "fail_closed" {
			if backend.Status().Mode == ledgerswitch.ModePostgres {
				d.ledger.SetPersistFailClosed(true)
				log.Printf("member-svc: LEDGER_PERSIST_MODE=fail_closed — money never enters a memory-only journal")
			} else {
				log.Printf("member-svc: LEDGER_PERSIST_MODE=fail_closed ignored in %s mode (shadow stays fail-open by design)", backend.Status().Mode)
			}
		}
	}
	// Lead wiring (Wave 16): durable PG journal feed for the parity job
	// (Track C); the TB feed is wired inside newTBEngine when a cluster
	// is configured.
	if ledgerRepo != nil {
		SetPGJournalSource(ledgerparity.RepoSource(ledgerRepo))
	}
	// --- Wave 33: member-facing innovations ---
	// Five self-contained engines (each lives in its own routes_*.go with
	// a package-level engine var; constructors are nil-safe on the store
	// handle and read vendor seams from env — ADVISOR_NLU_URL /
	// ADVISOR_TTS_URL, DIASPORA_FX_URL / DIASPORA_FUNDING_WEBHOOK_SECRET,
	// CREDITSCORE_PARTNER_KEYS). Money paths route through
	// d.moneyLedger() inside the constructors, so every posting is
	// TigerBeetle-primary in dual mode and fail-closed honoured in
	// postgres mode.
	d.wireAdvisor()
	d.wireCoop(geoDB)
	d.wireProof(geoDB)
	d.wireDiaspora(geoDB)
	d.wireCreditScore(geoDB)
	// --- end Wave 33 ---
	// --- end Wave 16 Track B ---
	// --- Wave 18: Mojaloop DFSP connector (docs/MOJALOOP.md) ---
	// Constructed AFTER the money backend exists: the engine takes the
	// ledgerswitch.Backend (never the concrete ledger) so every hub-
	// settlement posting is TigerBeetle-primary in dual mode. FAIL-
	// CLOSED: MOJALOOP_HUB_URL set without MOJALOOP_JWS_PUBLIC_KEY is a
	// boot abort (a hub can never be served unsigned). Hub mode without
	// MOJALOOP_DFSP_ID is likewise fatal.
	{
		var mojRepo mojaloop.Repo
		if geoDB != nil {
			d.mojaloopRepo = store.NewMojaloopRepo(geoDB)
			mojRepo = d.mojaloopRepo
		}
		mojEng, err := mojaloop.New(mojaloop.ConfigFromEnv(), d.moneyLedger(),
			mojaloop.WithResolver(memberPartyResolver{reg: d.members}))
		if err != nil {
			log.Fatalf("member-svc: mojaloop: %v", err)
		}
		mojEng.AttachRepo(mojRepo)
		mojEng.SetAuditHook(func(ev mojaloop.AuditEvent) {
			aud.Append(audit.Record{
				TenantID: ev.TenantID, Actor: ev.Actor, Action: ev.Action,
				EntityType: ev.EntityType, EntityID: ev.EntityID, After: ev.After,
			})
		})
		mojEng.SetFraudHook(d.mojaloopFraudHook)
		// Pre-open the hub-clearing / hub-payable accounts per tenant
		// (idempotent — dual mode opens on BOTH engines) and rehydrate
		// the tenant's transfers (DB-wins per transfer).
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := mojEng.OpenHubAccounts(t); err != nil {
				log.Printf("member-svc: mojaloop hub accounts %s: %v", t, err)
			}
			if err := mojEng.Restore(context.Background(), t); err != nil {
				log.Printf("member-svc: mojaloop restore %s: %v", t, err)
			}
		}
		d.mojaloop = mojEng
		log.Printf("member-svc: mojaloop DFSP connector mode=%s dfsp=%q", mojEng.Mode(), mojEng.DFSPID())
	}
	// --- end Wave 18 ---
	// Wave 6 (NFR-10): member registry (persons, RSAs, PIN lifecycle,
	// nominees) writes through to Postgres and rehydrates on boot. DB is
	// authoritative: restored state replaces the tenant's in-memory maps.
	if memberRepo != nil {
		d.members.SetRepo(memberRepo)
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := d.members.Restore(context.Background(), t); err != nil {
				log.Printf("member-svc: member registry restore %s: %v", t, err)
			}
		}
	}
	// Wave 10 (Track A, NFR-10): APA KPI engine (activity log,
	// assessments, WORM commission kind) writes through to Postgres and
	// rehydrates on boot. DB is authoritative: restored rows replace the
	// tenant's in-memory KPI state (agents.Engine.Restore).
	if agentRepo != nil {
		d.agents.AttachRepo(agentRepo)
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := d.agents.Restore(context.Background(), t); err != nil {
				log.Printf("member-svc: agents KPI restore %s: %v", t, err)
			}
		}
	}
	// Wave 11 (Track A, NFR-10): the instant top-up idempotency store
	// writes through to Postgres and rehydrates on boot (DB-wins per
	// reference) — a rail settlement webhook for a top-up initiated
	// before a restart now settles instead of failing closed with 404
	// UNKNOWN_REFERENCE (db/migrations/0022_instant_topup.sql).
	if instantRepo != nil {
		instantTopups.AttachRepo(instantRepo)
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := instantTopups.Restore(context.Background(), t); err != nil {
				log.Printf("member-svc: instant top-up restore %s: %v", t, err)
			}
		}
	}

	// --- Wave 13 Track C: NDPA + VAPT ---
	// Data-protection register (DPO, DPIA, processors, audit returns,
	// breaches, VAPT engagements) writes through to Postgres and
	// rehydrates on boot — DB-wins per entity (dataprotection.Engine.
	// Restore), mirroring the agents/instant repo-backed pattern above.
	if dpRepo != nil {
		d.dp.AttachRepo(dpRepo)
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := d.dp.Restore(context.Background(), t); err != nil {
				log.Printf("member-svc: dataprotection restore %s: %v", t, err)
			}
		}
	}
	// --- end Wave 13 Track C ---

	// --- Wave 13 Track E: migration + benefits SLA ---
	// M&A book-migration suite (batches, dual-running mapping,
	// dual-controlled RSA merge decisions): Postgres write-through + boot
	// restore — DB-wins per entity (migration.Engine.Restore), mirroring
	// the dataprotection repo-backed pattern above. The benefits-SLA
	// report needs no wiring: it is read-computed over the benefit-claim
	// snapshots via snapRepo.
	d.mig = migration.NewEngine()
	d.migRepo = migRepo
	if migRepo != nil {
		d.mig.AttachRepo(migRepo)
		for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if err := d.mig.Restore(context.Background(), t); err != nil {
				log.Printf("member-svc: migration restore %s: %v", t, err)
			}
		}
		log.Printf("member-svc: migration suite (batches, mapping, RSA merges) persists to Postgres (migration_batch, migration_map, rsa_merge)")
	}
	// --- end Wave 13 Track E ---

	// --- Wave 14 Track A: RSA merge execution seams ---
	// Close the Wave-13 mapping-level merge follow-up: executing an
	// APPROVED merge now drives the real merge, ledger-first — (1) the
	// duplicate->primary balance move posts under the idempotent ref
	// RSAMERGE:{tenant}:{mergeID} (Dr member-rsa:{duplicate} /
	// Cr member-rsa:{primary}), then (2) member.Registry.MergeRSA retires
	// the duplicate (same-person guard, association moves, terminal
	// MERGED status), and only then is the decision stamped EXECUTED.
	// Both seams are the in-process engines; ExecuteMerge fails closed
	// with 503 MERGE_ENGINE_UNWIRED (stays APPROVED) if ever unwired.
	d.mig.SetExecutionSeams(d.migMemberMerger(), d.migLedgerMover())
	// --- end Wave 14 Track A ---

	// Wave 3 event backbone: one bus attached to every engine. Kafka-backed
	// when KAFKA_BROKERS is set (failures logged, never fatal); in-process
	// bus otherwise (dev/tests). Engines publish after their locks release.
	{
		var bus events.Publisher = events.NewBus()
		if brokers := httpsrv.Getenv("KAFKA_BROKERS", ""); brokers != "" {
			kp := stream.NewPublisher(brokers)
			bus = kp.BusAdapter()
			log.Printf("member-svc: event backbone: Kafka publisher (%s)", brokers)
			// Wave 5: the BusAdapter is publish-only, so the in-process
			// bridge below never fires under Kafka — run resilient
			// consumers for the same bridge topics alongside it (group
			// "member-svc", at-least-once; the shared handlers are
			// idempotent). The context cancels on SIGINT/SIGTERM so the
			// consumers stop with the server's graceful shutdown.
			consumerCtx, stopConsumers := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stopConsumers()
			d.subscribeKafkaEvents(consumerCtx, stream.NewConsumer(brokers))
			// Wave 32 (transactional outbox): the direct publish above is
			// fire-and-forget by design (a Kafka outage must never break a
			// money path), so committed postings could lose their events.
			// The journal commit now also writes ledger_outbox in the same
			// transaction, and this relay drains it at-least-once. One
			// relay per cluster: all four ledger-writing services share
			// this journal database, so member-svc drains for everyone.
			if ledgerRepo != nil {
				relay := stream.NewOutboxRelay(ledgerRepo, stream.KafkaOutboxPublisher(kp),
					1*time.Second, 500)
				go relay.Run(consumerCtx)
				log.Printf("member-svc: ledger outbox relay running (at-least-once, dedupe on aggregate_id)")
			}
		} else {
			log.Printf("member-svc: event backbone: in-process bus (set KAFKA_BROKERS for Kafka)")
		}
		// Wave 24 (Dapr, optional sidecar): add the Dapr pub/sub sink
		// alongside the active backbone. Same fail-soft contract as the
		// Kafka BusAdapter — publish failures log-and-continue, money
		// paths never block on the sidecar. The in-process bridge keeps
		// the pre-fanout bus so subscribeEvents still recognises it.
		bridgeBus := bus
		if dcfg := dapr.ConfigFromEnv(); dcfg.Enabled() {
			bus = events.Fanout{bus, dapr.NewBusAdapter(dapr.NewClient(dcfg), "")}
			log.Printf("member-svc: dapr pub/sub sink added (pubsub=%s via 127.0.0.1:%d)", dapr.DefaultPubsub, dcfg.HTTPPort)
		}
		d.ledger.SetBus(bus)
		d.recon.SetBus(bus)
		d.retirees.SetBus(bus)
		d.onb.SetBus(bus)
		d.docupload.SetBus(bus)
		d.ekyc.SetBus(bus)
		d.kyctrig.SetBus(bus) // Wave 30: verification.trigger.opened fanout
		d.members.SetBus(bus)
		// Wave 18: mojaloop.transfer.committed/settled/reversed.
		d.mojaloop.SetBus(bus)
		// eKYC kyc.verified -> onboarding identity-evidence backfill +
		// activation (FR-520 bridge; see onboarding.go). In-process when
		// the bus is *events.Bus; under Kafka the consumers above deliver
		// the same handler.
		d.subscribeEvents(bridgeBus)
	}
	if snapRepo != nil {
		d.docslib.AttachSink(snapRepo)
		d.docupload.AttachSink(snapRepo)
		d.branch.AttachSink(snapRepo)
		d.disclosure.AttachSink(snapRepo)
		d.news.AttachSink(snapRepo)
		d.funds.AttachSink(snapRepo)
		d.tenants.AttachSink(snapRepo)
		d.ekyc.AttachSink(snapRepo)
		d.kyb.AttachSink(snapRepo)
		d.kyctrig.AttachSink(snapRepo) // Wave 30: durable trigger records + sweep watermarks
		d.pricing.AttachSink(snapRepo)
		d.partners.AttachSink(snapRepo)
		// Tranche-17 innovation engines (gap-5: no in-memory-only state).
		d.roundup.AttachSink(snapRepo)
		d.glidepath.AttachSink(snapRepo)
		d.literacy.AttachSink(snapRepo)
		d.claimsfast.AttachSink(snapRepo)
		// Wave 27: AC-05 dual-control-export requests survive restarts.
		d.tbexport.AttachSink(snapRepo)
		d.readiness.AttachSink(snapRepo)
		d.diaspora.AttachSink(snapRepo)
		d.fcy.AttachSink(snapRepo)
		d.regfile.AttachSink(snapRepo)
		d.esg.AttachSink(snapRepo)
		// Wave 30 (Track C): App Attest counter registry (replay
		// protection) survives restarts via the snapshot store; nil-safe
		// when the attestation seam is off.
		d.liveness.AttachAttestationSink(snapRepo)
		// Wave 4: retiree engine (liveness campaigns, suspension, payroll
		// runs) survives restarts via the snapshot store.
		d.retirees.AttachSink(snapRepo)
		d.recon.AttachSink(snapRepo) // reconciliation exceptions survive restarts
		d.snapRepo = snapRepo
		tenantList := httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo"))
		n := 0
		// "_global" holds cross-tenant snapshots (literacy lessons, diaspora
		// FX rates) in addition to each configured tenant.
		for _, t := range append(strings.Split(tenantList, ","), "_global") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			snaps, err := snapRepo.LoadSnapshots(context.Background(), t)
			if err != nil {
				log.Printf("member-svc: snapshot load %s: %v", t, err)
				continue
			}
			n += len(snaps)
			for name, restore := range map[string]func([]persist.Snapshot) error{
				"docslib": d.docslib.Restore, "docupload": d.docupload.Restore,
				"branch": d.branch.Restore, "disclosure": d.disclosure.Restore,
				"news": d.news.Restore, "funds": d.funds.Restore,
				"tenancy": d.tenants.Restore, "ekyc": d.ekyc.Restore, "kyb": d.kyb.Restore,
				"kyctrig": d.kyctrig.Restore, // Wave 30: trigger records survive restarts
				"roundup": d.roundup.Restore, "glidepath": d.glidepath.Restore,
				"literacy": d.literacy.Restore, "claimsfast": d.claimsfast.Restore,
				"tbexport":  d.tbexport.Restore,
				"readiness": d.readiness.Restore, "diaspora": d.diaspora.Restore,
				"fcy":     d.fcy.Restore,
				"regfile": d.regfile.Restore, "esg": d.esg.Restore,
				"pricing": d.pricing.Restore, "partners": d.partners.Restore,
				"retiree": d.retirees.Restore,
				"recon":   d.recon.Restore,
				// Wave 30 (Track C): App Attest counter registry.
				"liveness_attest": d.liveness.RestoreAttestation,
			} {
				if err := restore(snaps); err != nil {
					log.Printf("member-svc: restore %s/%s: %v", name, t, err)
				}
			}
			// Payroll schedules live on deps (no engine) — restore inline.
			for _, s := range persist.OfKind(snaps, "payroll.schedule") {
				var sc payroll.Schedule
				if err := json.Unmarshal(s.Payload, &sc); err == nil && sc.ID != "" {
					d.paySchedules[sc.ID] = sc
				}
			}
		}
		log.Printf("member-svc: rehydrated %d engine snapshots across [%s]", n, tenantList)
	}

	// Seed standard catalogues (idempotent — skip codes already restored).
	d.literacy.Seed()
	for _, t := range strings.Split(httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo")), ",") {
		if t = strings.TrimSpace(t); t != "" {
			d.docslib.SeedStandard(t)
			d.funds.SeedStandard(t)
		}
	}
	// Provision the default tenant unless restore already brought it back.
	defTenant := httpsrv.Getenv("DEFAULT_TENANT", "demo")
	if _, ok := d.tenants.Get(defTenant); !ok {
		if _, err := d.tenants.Provision(tenancy.Tenant{
			ID: defTenant, Name: httpsrv.Getenv("TENANT_NAME", "PFAEngine Demo PFA"),
			LicenseNo: httpsrv.Getenv("PENCOM_LICENSE_NO", "PFA-0000"),
		}); err != nil {
			log.Printf("member-svc: default tenant provision: %v", err)
		}
	}
	// Rehydrate persisted cases for configured tenants (boot warm-up).
	// CASEMGMT_TENANTS is a comma-separated tenant list; defaults to the
	// DEFAULT_TENANT (or "demo").
	if caseRepo != nil {
		tenantList := httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo"))
		n := 0
		for _, t := range strings.Split(tenantList, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if rows, err := caseRepo.Cases(context.Background(), t); err == nil {
				for _, c := range rows {
					caseEngine.Load(c)
					n++
				}
			}
		}
		log.Printf("member-svc: casemgmt rehydrated %d cases across [%s]", n, tenantList)
	}
	// Wave 4 (gap: innovate rows were write-only): rehydrate innovation
	// engines (fraud queue, embedded API keys/webhooks, agent network,
	// succession nominations, mortgage applications, escalation rules)
	// from the durable innovate store on boot. Loaders are idempotent
	// upserts that advance each engine's ID sequence past restored IDs.
	if innovateRepo != nil {
		ctx := context.Background()
		tenantList := httpsrv.Getenv("CASEMGMT_TENANTS", httpsrv.Getenv("DEFAULT_TENANT", "demo"))
		n := 0
		for _, t := range strings.Split(tenantList, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if rows, err := innovateRepo.FraudCases(ctx, t, false); err == nil {
				for _, c := range rows {
					d.fraud.LoadCase(c)
					n++
				}
			}
			if rows, err := innovateRepo.APIKeys(ctx, t); err == nil {
				for _, k := range rows {
					d.embedded.LoadKey(k)
					n++
				}
			}
			if rows, err := innovateRepo.Webhooks(ctx, t); err == nil {
				for _, w := range rows {
					d.embedded.LoadWebhook(w)
					n++
				}
			}
			if rows, err := innovateRepo.Agents(ctx, t); err == nil {
				for _, a := range rows {
					d.agents.LoadAgent(a)
					n++
				}
			}
			if rows, err := innovateRepo.AgentEnrolments(ctx, t); err == nil {
				for _, e := range rows {
					d.agents.LoadEnrolment(e)
					n++
				}
			}
			if rows, err := innovateRepo.AgentCommissions(ctx, t); err == nil {
				for _, c := range rows {
					d.agents.LoadCommission(c)
					n++
				}
			}
			if rows, err := innovateRepo.Nominations(ctx, t); err == nil {
				for _, s := range rows {
					d.succession.Load(s)
					n++
				}
			}
			if rows, err := innovateRepo.MortgageApps(ctx, t, ""); err == nil {
				for _, a := range rows {
					d.mortgage.Load(a)
					n++
				}
			}
			if rows, err := innovateRepo.EscalationRules(ctx, t); err == nil {
				for _, r := range rows {
					d.escalation.LoadRule(r)
					n++
				}
			}
		}
		log.Printf("member-svc: innovations rehydrated %d records across [%s]", n, tenantList)
	}
	// Default staff rosters (round-robin auto-assignment); override via
	// POST /api/v1/cases/roster.
	caseEngine.SetRoster(casemgmt.QueueFraudOps, []string{"fraud-ops-1", "fraud-ops-2"})
	caseEngine.SetRoster(casemgmt.QueueMemberServices, []string{"cs-1", "cs-2", "cs-3"})
	caseEngine.SetRoster(casemgmt.QueueBenefits, []string{"benefits-1"})
	caseEngine.SetRoster(casemgmt.QueueCompliance, []string{"compliance-1"})
	caseEngine.SetRoster(casemgmt.QueueOperations, []string{"ops-1"})

	// Staff authorization seam (Wave: Permify adoption, docs/PERMIFY.md).
	// PERMIFY_URL unset -> in-process authorizer and the middleware is a
	// passthrough (zero behavior change). PERMIFY_URL set -> shadow by
	// default (decisions logged, never enforced); PERMIFY_MODE=enforce
	// turns decisions live with fail-closed approval/settle/move-money.
	d.authz, d.authzMode = permify.NewAuthorizerFromEnv()
	log.Printf("member-svc: authorizer: %s (PERMIFY_URL=%q PERMIFY_MODE=%q)",
		d.authzMode, httpsrv.Getenv("PERMIFY_URL", ""), httpsrv.Getenv("PERMIFY_MODE", ""))

	// Wave 21 (Permify completion): record the maker-checker `creator`
	// relation when approval resources are created (best-effort-with-
	// audit; never fails a request; no-op when PERMIFY_URL is unset).
	d.syncer = permify.NewSyncerFromEnv()
	d.syncer.SetAudit(func(ev permify.SyncEvent) {
		after := map[string]any{}
		if ev.Entity != nil {
			after["entity"] = ev.Entity.Type + ":" + ev.Entity.ID
		}
		if ev.Err != nil {
			after["error"] = ev.Err.Error()
		}
		d.audit.Append(audit.Record{TenantID: ev.Tenant, Actor: ev.Subject, Action: ev.Action,
			EntityType: "permify_relation", EntityID: ev.Subject, After: after})
	})

	srv := httpsrv.New("member-svc", ":"+httpsrv.Getenv("PORT", "8096"), d.handler())
	log.Fatal(srv.Run())
}

// routeEntry is one registered API route.
type routeEntry struct {
	method  string
	pattern string
	handler func(*deps) http.HandlerFunc
}

// apiRoutes is the single source of truth for the mux and the exported
// route table (OpenAPI contract test).
var apiRoutes = []routeEntry{
	{"POST", "/api/v1/members", func(d *deps) http.HandlerFunc { return d.createMember }},
	{"GET", "/api/v1/members", func(d *deps) http.HandlerFunc { return d.listMembers }},
	{"POST", "/api/v1/members/{id}/alive", func(d *deps) http.HandlerFunc { return d.submitAlive }},
	{"GET", "/api/v1/members/{id}/alive", func(d *deps) http.HandlerFunc { return d.aliveStatus }},
	{"PUT", "/api/v1/members/{id}/locale", func(d *deps) http.HandlerFunc { return d.setLocale }},
	{"GET", "/api/v1/members/{id}/locale", func(d *deps) http.HandlerFunc { return d.getLocale }},
	{"GET", "/api/v1/members/{id}/balance", func(d *deps) http.HandlerFunc { return d.balance }},
	{"POST", "/api/v1/members/{id}/rsa", func(d *deps) http.HandlerFunc { return d.openMemberRSA }},
	{"POST", "/api/v1/members/{id}/login", func(d *deps) http.HandlerFunc { return d.createMemberLoginStaff }},
	{"POST", "/api/v1/members/{id}/pin/ack", func(d *deps) http.HandlerFunc { return d.ackMemberPIN }},
	{"GET", "/api/v1/members/{id}/statement", func(d *deps) http.HandlerFunc { return d.statementJSON }},
	{"POST", "/api/v1/statements/verify", func(d *deps) http.HandlerFunc { return d.verifyStatement }},
	{"POST", "/api/v1/contributions/upload", func(d *deps) http.HandlerFunc { return d.uploadContributions }},
	{"GET", "/api/v1/recon/exceptions", func(d *deps) http.HandlerFunc { return d.exceptions }},
	{"POST", "/api/v1/recon/exceptions/{id}/resolve", func(d *deps) http.HandlerFunc { return d.resolveException }},
	{"POST", "/api/v1/onboarding", func(d *deps) http.HandlerFunc { return d.createOnboardingCase }},
	{"GET", "/api/v1/onboarding/{id}", func(d *deps) http.HandlerFunc { return d.getOnboardingCase }},
	{"POST", "/api/v1/onboarding/{id}/steps/{step}", func(d *deps) http.HandlerFunc { return d.completeOnboardingStep }},
	{"POST", "/api/v1/onboarding/{id}/approve", func(d *deps) http.HandlerFunc { return d.approveOnboarding }},
	{"POST", "/api/v1/onboarding/{id}/reject", func(d *deps) http.HandlerFunc { return d.rejectOnboarding }},
	{"GET", "/api/v1/audit/export", func(d *deps) http.HandlerFunc { return d.auditExport }},
	{"GET", "/api/v1/mpg/floor", func(d *deps) http.HandlerFunc { return d.mpgFloor }},
	{"POST", "/api/v1/ppf/contributions", func(d *deps) http.HandlerFunc { return d.createPPFContribution }},
	{"GET", "/api/v1/ppf/contributions", func(d *deps) http.HandlerFunc { return d.listPPF }},
	{"POST", "/api/v1/mpg/assessments", func(d *deps) http.HandlerFunc { return d.assessMPG }},
	{"GET", "/api/v1/mpg/assessments", func(d *deps) http.HandlerFunc { return d.listMPG }},
	{"GET", "/api/v1/pencare/fund", func(d *deps) http.HandlerFunc { return d.pencareFund }},
	{"POST", "/api/v1/pencare/fund/contributions", func(d *deps) http.HandlerFunc { return d.createPenCareContribution }},
	{"GET", "/api/v1/pencare/fund/contributions", func(d *deps) http.HandlerFunc { return d.listPenCareContributions }},
	{"POST", "/api/v1/pencare/enrollees", func(d *deps) http.HandlerFunc { return d.enrollPenCare }},
	{"GET", "/api/v1/pencare/enrollees", func(d *deps) http.HandlerFunc { return d.listPenCareEnrollees }},
	{"POST", "/api/v1/pencare/cards", func(d *deps) http.HandlerFunc { return d.requestPenCareCard }},
	{"GET", "/api/v1/pencare/cards", func(d *deps) http.HandlerFunc { return d.listPenCareCards }},
	{"POST", "/api/v1/pencare/premiums", func(d *deps) http.HandlerFunc { return d.payPenCarePremium }},
	{"GET", "/api/v1/pencare/premiums", func(d *deps) http.HandlerFunc { return d.listPenCarePremiums }},
	{"POST", "/api/v1/investment/mandates", func(d *deps) http.HandlerFunc { return d.createMandate }},
	{"GET", "/api/v1/investment/mandates", func(d *deps) http.HandlerFunc { return d.listMandates }},
	{"POST", "/api/v1/investment/config", func(d *deps) http.HandlerFunc { return d.setInvConfig }},
	{"POST", "/api/v1/investment/commitments", func(d *deps) http.HandlerFunc { return d.createCommitment }},
	{"GET", "/api/v1/investment/commitments", func(d *deps) http.HandlerFunc { return d.listCommitments }},
	{"POST", "/api/v1/investment/deployments", func(d *deps) http.HandlerFunc { return d.createDeployment }},
	{"GET", "/api/v1/investment/deployments", func(d *deps) http.HandlerFunc { return d.listDeployments }},
	{"GET", "/api/v1/investment/exposure", func(d *deps) http.HandlerFunc { return d.invExposure }},
	{"POST", "/api/v1/advisory/project", func(d *deps) http.HandlerFunc { return d.advisoryProject }},
	{"POST", "/api/v1/escalation/rules", func(d *deps) http.HandlerFunc { return d.escalationEnrol }},
	{"GET", "/api/v1/escalation/rules", func(d *deps) http.HandlerFunc { return d.escalationList }},
	{"POST", "/api/v1/escalation/tick", func(d *deps) http.HandlerFunc { return d.escalationTick }},
	{"POST", "/api/v1/escalation/optout", func(d *deps) http.HandlerFunc { return d.escalationOptOut }},
	{"POST", "/api/v1/roundup/wallets", func(d *deps) http.HandlerFunc { return d.roundupOpen }},
	{"POST", "/api/v1/roundup/sweeps", func(d *deps) http.HandlerFunc { return d.roundupSweep }},
	{"GET", "/api/v1/roundup/wallets", func(d *deps) http.HandlerFunc { return d.roundupWallet }},
	{"POST", "/api/v1/glidepath/members", func(d *deps) http.HandlerFunc { return d.glidepathRegister }},
	{"GET", "/api/v1/glidepath/members", func(d *deps) http.HandlerFunc { return d.glidepathGet }},
	{"POST", "/api/v1/glidepath/birthday", func(d *deps) http.HandlerFunc { return d.glidepathBirthday }},
	{"POST", "/api/v1/glidepath/elect", func(d *deps) http.HandlerFunc { return d.glidepathElect }},
	{"GET", "/api/v1/literacy/catalogue", func(d *deps) http.HandlerFunc { return d.literacyCatalogue }},
	{"POST", "/api/v1/literacy/answer", func(d *deps) http.HandlerFunc { return d.literacyAnswer }},
	{"GET", "/api/v1/literacy/score", func(d *deps) http.HandlerFunc { return d.literacyScore }},
	{"POST", "/api/v1/mortgage/applications", func(d *deps) http.HandlerFunc { return d.mortgageApply }},
	{"GET", "/api/v1/mortgage/applications", func(d *deps) http.HandlerFunc { return d.mortgageList }},
	{"POST", "/api/v1/mortgage/decisions", func(d *deps) http.HandlerFunc { return d.mortgageDecide }},
	{"POST", "/api/v1/claimsfast/packs", func(d *deps) http.HandlerFunc { return d.claimsOpen }},
	{"GET", "/api/v1/claimsfast/packs", func(d *deps) http.HandlerFunc { return d.claimsGet }},
	{"POST", "/api/v1/claimsfast/complete", func(d *deps) http.HandlerFunc { return d.claimsComplete }},
	{"POST", "/api/v1/succession/nominations", func(d *deps) http.HandlerFunc { return d.successionNominate }},
	{"GET", "/api/v1/succession/nominations", func(d *deps) http.HandlerFunc { return d.successionGet }},
	{"GET", "/api/v1/succession/due", func(d *deps) http.HandlerFunc { return d.successionDue }},
	{"POST", "/api/v1/fraud/screen", func(d *deps) http.HandlerFunc { return d.fraudScreen }},
	{"GET", "/api/v1/fraud/cases", func(d *deps) http.HandlerFunc { return d.fraudCases }},
	{"POST", "/api/v1/fraud/resolve", func(d *deps) http.HandlerFunc { return d.fraudResolve }},
	{"POST", "/api/v1/ml/fraud/screen", func(d *deps) http.HandlerFunc { return d.mlFraudScreen }},
	{"GET", "/api/v1/ml/health", func(d *deps) http.HandlerFunc { return d.mlHealth }},
	{"POST", "/api/v1/readiness/reports", func(d *deps) http.HandlerFunc { return d.readinessCompute }},
	{"GET", "/api/v1/readiness/reports", func(d *deps) http.HandlerFunc { return d.readinessList }},
	{"POST", "/api/v1/diaspora/members", func(d *deps) http.HandlerFunc { return d.diasporaEnrol }},
	{"POST", "/api/v1/diaspora/rates", func(d *deps) http.HandlerFunc { return d.diasporaSetRate }},
	{"POST", "/api/v1/diaspora/contributions", func(d *deps) http.HandlerFunc { return d.diasporaContribute }},
	{"GET", "/api/v1/diaspora/contributions", func(d *deps) http.HandlerFunc { return d.diasporaList }},
	// Wave 7: Fund VII FCY (USD) surface — docs/FCY.md. Mutations are
	// staff-gated; reads are member-scoped (staff or OwnsRSA self-service).
	{"POST", "/api/v1/members/{id}/fcy/account", func(d *deps) http.HandlerFunc { return d.fcyOpenAccount }},
	{"POST", "/api/v1/members/{id}/fcy/contributions", func(d *deps) http.HandlerFunc { return d.fcyContribute }},
	{"POST", "/api/v1/members/{id}/fcy/withdrawals", func(d *deps) http.HandlerFunc { return d.fcyWithdraw }},
	{"GET", "/api/v1/members/{id}/fcy/balance", func(d *deps) http.HandlerFunc { return d.fcyBalance }},
	{"GET", "/api/v1/members/{id}/fcy/statement", func(d *deps) http.HandlerFunc { return d.fcyStatement }},
	{"POST", "/api/v1/fcy/returns", func(d *deps) http.HandlerFunc { return d.fcyInitiateReturn }},
	{"GET", "/api/v1/fcy/returns/{ref}", func(d *deps) http.HandlerFunc { return d.fcyReturnGet }},
	// Wave 8: PenCom Sep-2025 FCY guidelines — pre-retirement notice,
	// retirement sub-balance withdrawals, early-withdrawal tax remittance.
	{"POST", "/api/v1/members/{id}/fcy/retirement-notice", func(d *deps) http.HandlerFunc { return d.fcyRetirementNotice }},
	{"POST", "/api/v1/members/{id}/fcy/retirement-withdrawals", func(d *deps) http.HandlerFunc { return d.fcyRetirementWithdraw }},
	{"POST", "/api/v1/members/{id}/fcy/tax-remittances/{taxId}/remitted", func(d *deps) http.HandlerFunc { return d.fcyTaxRemitted }},
	{"POST", "/api/v1/agents", func(d *deps) http.HandlerFunc { return d.agentsAccredit }},
	{"POST", "/api/v1/agents/enrolments", func(d *deps) http.HandlerFunc { return d.agentsEnrol }},
	{"POST", "/api/v1/agents/commissions", func(d *deps) http.HandlerFunc { return d.agentsCommission }},
	{"GET", "/api/v1/agents/leaderboard", func(d *deps) http.HandlerFunc { return d.agentsLeaderboard }},
	{"POST", "/api/v1/embedded/keys", func(d *deps) http.HandlerFunc { return d.embeddedIssueKey }},
	{"POST", "/api/v1/embedded/webhooks", func(d *deps) http.HandlerFunc { return d.embeddedSubscribe }},
	{"POST", "/api/v1/embedded/dispatch", func(d *deps) http.HandlerFunc { return d.embeddedDispatch }},
	{"POST", "/api/v1/regfile/filings", func(d *deps) http.HandlerFunc { return d.regfileSchedule }},
	{"GET", "/api/v1/regfile/filings", func(d *deps) http.HandlerFunc { return d.regfileList }},
	{"POST", "/api/v1/regfile/generate", func(d *deps) http.HandlerFunc { return d.regfileGenerate }},
	{"POST", "/api/v1/regfile/file", func(d *deps) http.HandlerFunc { return d.regfileFile }},
	// Wave 10 (Track B): CSSA policy surface (Sep-2025 shared-services
	// circular) + the Wave-8 awareness-campaign route (routes_cssa.go).
	// The regfile persist sink + per-tenant Restore already cover the CSSA
	// registry (snapshot kind "regfile.cssa").
	{"POST", "/api/v1/regfile/cssa", func(d *deps) http.HandlerFunc { return d.cssaRegister }},
	{"GET", "/api/v1/regfile/cssa", func(d *deps) http.HandlerFunc { return d.cssaList }},
	{"POST", "/api/v1/regfile/cssa/{id}/review", func(d *deps) http.HandlerFunc { return d.cssaReview }},
	{"POST", "/api/v1/tenants/{tenant}/retirees/awareness-campaign", func(d *deps) http.HandlerFunc { return d.retireeAwarenessCampaign }},
	{"POST", "/api/v1/esg/reports", func(d *deps) http.HandlerFunc { return d.esgReport }},
	{"GET", "/api/v1/esg/rollup", func(d *deps) http.HandlerFunc { return d.esgRollup }},
	// Tranche 20: unified case management + CRM
	{"GET", "/api/v1/cases", func(d *deps) http.HandlerFunc { return d.casesList }},
	{"POST", "/api/v1/cases", func(d *deps) http.HandlerFunc { return d.casesOpen }},
	{"GET", "/api/v1/cases/stats", func(d *deps) http.HandlerFunc { return d.caseStats }},
	{"POST", "/api/v1/cases/sweep", func(d *deps) http.HandlerFunc { return d.caseSweep }},
	{"POST", "/api/v1/cases/roster", func(d *deps) http.HandlerFunc { return d.casesRoster }},
	{"GET", "/api/v1/cases/{id}", func(d *deps) http.HandlerFunc { return d.caseGet }},
	{"POST", "/api/v1/cases/{id}/transition", func(d *deps) http.HandlerFunc { return d.caseTransition }},
	{"POST", "/api/v1/cases/{id}/assign", func(d *deps) http.HandlerFunc { return d.caseAssign }},
	{"POST", "/api/v1/cases/{id}/comments", func(d *deps) http.HandlerFunc { return d.caseComment }},
	{"POST", "/api/v1/cases/{id}/tasks", func(d *deps) http.HandlerFunc { return d.caseAddTask }},
	{"POST", "/api/v1/cases/{id}/tasks/{taskId}/complete", func(d *deps) http.HandlerFunc { return d.caseCompleteTask }},
	{"POST", "/api/v1/cases/{id}/link", func(d *deps) http.HandlerFunc { return d.caseLink }},
	{"POST", "/api/v1/cases/{id}/resolve", func(d *deps) http.HandlerFunc { return d.caseResolve }},
	{"POST", "/api/v1/cases/{id}/escalate", func(d *deps) http.HandlerFunc { return d.caseEscalate }},
	{"POST", "/api/v1/cases/{id}/csat", func(d *deps) http.HandlerFunc { return d.caseRate }},
	{"GET", "/api/v1/members/{id}/cases", func(d *deps) http.HandlerFunc { return d.memberCases }},
	{"POST", "/api/v1/members/{id}/cases", func(d *deps) http.HandlerFunc { return d.memberRaiseCase }},
	{"GET", "/api/v1/crm/members/{id}/360", func(d *deps) http.HandlerFunc { return d.crmMember360 }},
	{"POST", "/api/v1/crm/interactions", func(d *deps) http.HandlerFunc { return d.crmRecordInteraction }},
	{"GET", "/api/v1/crm/members/{id}/timeline", func(d *deps) http.HandlerFunc { return d.crmTimeline }},
	{"GET", "/api/v1/crm/segments/{tag}/members", func(d *deps) http.HandlerFunc { return d.crmSegmentMembers }},
	{"GET", "/api/v1/crm/campaigns", func(d *deps) http.HandlerFunc { return d.crmCampaigns }},
	{"POST", "/api/v1/crm/campaigns", func(d *deps) http.HandlerFunc { return d.crmCampaigns }},
	{"POST", "/api/v1/crm/campaigns/{id}/launch", func(d *deps) http.HandlerFunc { return d.crmLaunchCampaign }},
	{"GET", "/api/v1/crm/complaints/register", func(d *deps) http.HandlerFunc { return d.crmComplaintsRegister }},
	// Tranche 21: PenCom-parity regulatory surface
	{"GET", "/api/v1/forms", func(d *deps) http.HandlerFunc { return d.formsList }},
	{"POST", "/api/v1/forms/publish", func(d *deps) http.HandlerFunc { return d.formPublish }},
	{"GET", "/api/v1/forms/versions", func(d *deps) http.HandlerFunc { return d.formVersions }},
	{"GET", "/api/v1/forms/{id}", func(d *deps) http.HandlerFunc { return d.formGet }},
	{"POST", "/api/v1/documents", func(d *deps) http.HandlerFunc { return d.docSubmit }},
	{"POST", "/api/v1/documents/upload", func(d *deps) http.HandlerFunc { return d.docUploadBlob }},
	{"GET", "/api/v1/documents/{id}/url", func(d *deps) http.HandlerFunc { return d.docDownloadURL }},
	{"GET", "/api/v1/documents/mine", func(d *deps) http.HandlerFunc { return d.docMine }},
	{"GET", "/api/v1/documents/pending", func(d *deps) http.HandlerFunc { return d.docPending }},
	{"POST", "/api/v1/documents/{id}/review", func(d *deps) http.HandlerFunc { return d.docReview }},
	{"GET", "/api/v1/branches", func(d *deps) http.HandlerFunc { return d.branchList }},
	{"POST", "/api/v1/branches", func(d *deps) http.HandlerFunc { return d.branchAdd }},
	{"GET", "/api/v1/branches/{id}/availability", func(d *deps) http.HandlerFunc { return d.branchAvailability }},
	{"POST", "/api/v1/branches/{id}/geocode", func(d *deps) http.HandlerFunc { return d.branchGeocode }},
	{"POST", "/api/v1/appointments", func(d *deps) http.HandlerFunc { return d.apptBook }},
	{"GET", "/api/v1/appointments", func(d *deps) http.HandlerFunc { return d.apptList }},
	{"POST", "/api/v1/appointments/{id}/transition", func(d *deps) http.HandlerFunc { return d.apptTransition }},
	{"GET", "/api/v1/disclosures", func(d *deps) http.HandlerFunc { return d.disclosureList }},
	{"POST", "/api/v1/disclosures", func(d *deps) http.HandlerFunc { return d.disclosurePublish }},
	{"GET", "/api/v1/news", func(d *deps) http.HandlerFunc { return d.newsFeed }},
	{"GET", "/api/v1/news/drafts", func(d *deps) http.HandlerFunc { return d.newsDrafts }},
	{"POST", "/api/v1/news", func(d *deps) http.HandlerFunc { return d.newsCreate }},
	{"POST", "/api/v1/news/{id}/publish", func(d *deps) http.HandlerFunc { return d.newsPublish }},
	{"POST", "/api/v1/news/{id}/archive", func(d *deps) http.HandlerFunc { return d.newsArchive }},
	{"POST", "/api/v1/funds/{id}/nav", func(d *deps) http.HandlerFunc { return d.fundPublishNAV }},
	{"GET", "/api/v1/funds/{id}/nav/series", func(d *deps) http.HandlerFunc { return d.fundSeries }},
	{"GET", "/api/v1/funds/performance", func(d *deps) http.HandlerFunc { return d.fundPerformance }},
	{"GET", "/api/v1/tenancy/license", func(d *deps) http.HandlerFunc { return d.licenseGet }},
	{"PUT", "/api/v1/tenancy/license", func(d *deps) http.HandlerFunc { return d.licenseSet }},
	// Tranche 22: next-generation eKYC/KYB
	{"POST", "/api/v1/ekyc/sessions", func(d *deps) http.HandlerFunc { return d.ekycStart }},
	{"GET", "/api/v1/ekyc/sessions", func(d *deps) http.HandlerFunc { return d.ekycList }},
	{"GET", "/api/v1/ekyc/sessions/{id}", func(d *deps) http.HandlerFunc { return d.ekycGet }},
	{"POST", "/api/v1/ekyc/sessions/{id}/document", func(d *deps) http.HandlerFunc { return d.ekycSubmitDocument }},
	{"POST", "/api/v1/ekyc/sessions/{id}/identity", func(d *deps) http.HandlerFunc { return d.ekycVerifyIdentity }},
	{"POST", "/api/v1/ekyc/sessions/{id}/biometric", func(d *deps) http.HandlerFunc { return d.ekycSubmitBiometric }},
	// Gap 9: challenge-response (active) liveness
	{"POST", "/api/v1/ekyc/sessions/{id}/challenge", func(d *deps) http.HandlerFunc { return d.ekycIssueChallenge }},
	{"POST", "/api/v1/ekyc/sessions/{id}/challenge/respond", func(d *deps) http.HandlerFunc { return d.ekycRespondChallenge }},
	// Wave 20 (Track B): action-PAIRED liveness for high-assurance flows —
	// issue a challenge bound to action_type+action_ref, then complete it
	// for a single-use pairing ticket (docs/LIVENESS.md).
	{"POST", "/api/v1/liveness/challenges", func(d *deps) http.HandlerFunc { return d.livenessIssueForAction }},
	{"POST", "/api/v1/liveness/verify", func(d *deps) http.HandlerFunc { return d.livenessVerifyPairing }},
	{"POST", "/api/v1/ekyc/sessions/{id}/decide", func(d *deps) http.HandlerFunc { return d.ekycDecide }},
	{"POST", "/api/v1/ekyc/sessions/{id}/override", func(d *deps) http.HandlerFunc { return d.ekycOverride }},
	{"GET", "/api/v1/ekyc/health", func(d *deps) http.HandlerFunc { return d.ekycHealth }},
	{"POST", "/api/v1/kyb/businesses", func(d *deps) http.HandlerFunc { return d.kybSubmit }},
	{"GET", "/api/v1/kyb/businesses", func(d *deps) http.HandlerFunc { return d.kybList }},
	{"GET", "/api/v1/kyb/businesses/{id}", func(d *deps) http.HandlerFunc { return d.kybGet }},
	{"POST", "/api/v1/kyb/businesses/{id}/review", func(d *deps) http.HandlerFunc { return d.kybReview }},
	// Gap 3: payroll provider integration (ERPNext/Frappe HR) + PSSP files.
	{"POST", "/api/v1/payroll/erpnext/sync", func(d *deps) http.HandlerFunc { return d.payrollERPNextSync }},
	{"POST", "/api/v1/payroll/schedules/{id}/push", func(d *deps) http.HandlerFunc { return d.payrollPush }},
	{"POST", "/api/v1/payroll/pssp/import", func(d *deps) http.HandlerFunc { return d.psspImport }},
	{"GET", "/api/v1/payroll/pssp/export", func(d *deps) http.HandlerFunc { return d.psspExport }},
	// Gap 4: PenCom rails (PENCAP recapture, RTS transfers, PSSP channel).
	{"POST", "/api/v1/pencom/recapture", func(d *deps) http.HandlerFunc { return d.pencomRecaptureSubmit }},
	{"GET", "/api/v1/pencom/recapture/{batchId}", func(d *deps) http.HandlerFunc { return d.pencomRecaptureResults }},
	{"POST", "/api/v1/pencom/transfers", func(d *deps) http.HandlerFunc { return d.pencomTransferInitiate }},
	{"GET", "/api/v1/pencom/transfers", func(d *deps) http.HandlerFunc { return d.pencomTransfersInbound }},
	{"POST", "/api/v1/pencom/transfers/{id}/confirm", func(d *deps) http.HandlerFunc { return d.pencomTransferConfirm }},
	{"POST", "/api/v1/pencom/pssp/schedules", func(d *deps) http.HandlerFunc { return d.psspSubmit }},
	{"GET", "/api/v1/pencom/pssp/schedules/{ref}", func(d *deps) http.HandlerFunc { return d.psspStatus }},
	// Wave-2 money path: PRA s.11 late-remittance penalty report (BR-12).
	{"GET", "/api/v1/pencom/penalties/report", func(d *deps) http.HandlerFunc { return d.pencomPenaltyReport }},
	// Wave-3 scheduler job triggers (staff-gated; called by cmd/scheduler).
	{"POST", "/api/v1/jobs/retiree-campaign", func(d *deps) http.HandlerFunc { return d.jobRetireeCampaign }},
	{"POST", "/api/v1/jobs/retiree-payroll-run", func(d *deps) http.HandlerFunc { return d.jobRetireePayrollRun }},
	{"POST", "/api/v1/jobs/statements-generate", func(d *deps) http.HandlerFunc { return d.jobStatementsGenerate }},
	{"POST", "/api/v1/jobs/audit-verify", func(d *deps) http.HandlerFunc { return d.jobAuditVerify }},
	{"POST", "/api/v1/jobs/penalties-accrue", func(d *deps) http.HandlerFunc { return d.jobPenaltiesAccrue }},
	// Wave 8: PenCom Sep-2025 FCY guidelines — daily/monthly USD rendition.
	{"POST", "/api/v1/jobs/fcy-usd-report", func(d *deps) http.HandlerFunc { return d.jobFCYUSDReport }},
	// Wave 9 (G5 follow-up): daily seclend/repo MTM confirmations + 300%
	// breach refunds (Sep-2025 circular rules (d)/(e)).
	{"POST", "/api/v1/jobs/seclend-mtm", func(d *deps) http.HandlerFunc { return d.jobSecLendMTM }},
	// Wave 9 (G1 follow-up): PPP auto-conversion to the CPS after 1 month
	// of formal-sector remittances (Sep-2025 PPP Guidelines).
	{"POST", "/api/v1/jobs/ppp-cps-conversion", func(d *deps) http.HandlerFunc { return d.jobPPPCPSConversion }},
	// Wave 10 (Track B): daily CSSA annual-review breach alarm (Sep-2025
	// shared-services circular); breaches mirror into the WORM audit chain.
	{"POST", "/api/v1/jobs/cssa-breaches", func(d *deps) http.HandlerFunc { return d.jobCSSABreaches }},
	// Wave 12 (Track B): daily PRA 2014 s.4(5) group-life expiry sweep;
	// expiries mirror into the WORM audit chain and degrade the employer
	// COMPLIANT→WATCH (DEFAULTING stays manual).
	{"POST", "/api/v1/jobs/group-life-sweep", func(d *deps) http.HandlerFunc { return d.jobGroupLifeSweep }},
	// Gap 10: pricing product surface + distribution partner network.
	{"GET", "/api/v1/pricing/catalog", func(d *deps) http.HandlerFunc { return d.pricingCatalog }},
	{"POST", "/api/v1/pricing/quote", func(d *deps) http.HandlerFunc { return d.pricingQuote }},
	{"GET", "/api/v1/pricing/plan", func(d *deps) http.HandlerFunc { return d.pricingPlanGet }},
	{"PUT", "/api/v1/pricing/plan", func(d *deps) http.HandlerFunc { return d.pricingPlanPut }},
	{"POST", "/api/v1/partners", func(d *deps) http.HandlerFunc { return d.partnersOnboard }},
	{"GET", "/api/v1/partners", func(d *deps) http.HandlerFunc { return d.partnersList }},
	{"POST", "/api/v1/partners/{id}/approve", func(d *deps) http.HandlerFunc { return d.partnersApprove }},
	{"POST", "/api/v1/partners/{id}/suspend", func(d *deps) http.HandlerFunc { return d.partnersSuspend }},
	{"GET", "/api/v1/partners/{id}/settlement", func(d *deps) http.HandlerFunc { return d.partnersSettlement }},
	{"POST", "/api/v1/partners/attribute", func(d *deps) http.HandlerFunc { return d.partnersAttribute }},
	{"POST", "/api/v1/partners/accruals", func(d *deps) http.HandlerFunc { return d.partnersAccrue }},
	// Geospatial: PostGIS KNN nearest-branch + state coverage.
	{"GET", "/api/v1/geo/branches/nearest", func(d *deps) http.HandlerFunc { return d.geoBranchesNearest }},
	{"GET", "/api/v1/geo/coverage", func(d *deps) http.HandlerFunc { return d.geoCoverage }},
	// Channels: Africa's Talking USSD callback (INT-08, BR-09 parity; docs/USSD.md).
	{"POST", "/api/v1/ussd/callback", func(d *deps) http.HandlerFunc { return d.ussdCallback }},
	// Wave 9 (Track C): member-facing self-service — G8 programmed-withdrawal
	// projection, G10 consolidated retirement view, G14 transfer tracking,
	// G9 instant PPP/VC top-up rails (docs/PROJECTION.md, docs/RAILS.md).
	{"GET", "/api/v1/members/{id}/retirement-projection", func(d *deps) http.HandlerFunc { return d.retirementProjection }},
	{"GET", "/api/v1/members/{id}/retirement-view", func(d *deps) http.HandlerFunc { return d.retirementView }},
	{"GET", "/api/v1/transfers/{id}/tracking", func(d *deps) http.HandlerFunc { return d.transferTracking }},
	{"POST", "/api/v1/contributions/instant", func(d *deps) http.HandlerFunc { return d.instantTopup }},
	// Wave 10 (Track A): durable APA KPI surface — activity log
	// (idempotent by ref), AUM-attributed assessment run (one assessment
	// per agent/period, 409 on repeat), assessment listing. Persisted via
	// store.AgentRepo (db/migrations/0021_apa_persistence.sql).
	{"POST", "/api/v1/agents/{id}/activity", func(d *deps) http.HandlerFunc { return d.agentsRecordActivity }},
	{"POST", "/api/v1/agents/{id}/assess", func(d *deps) http.HandlerFunc { return d.agentsAssess }},
	{"GET", "/api/v1/agents/assessments", func(d *deps) http.HandlerFunc { return d.agentsListAssessments }},
	// Wave 10 (Track C): instant-rail signed settlement webhook (public
	// mount, HMAC-verified in the handler — see routes_webhooks.go) and
	// the staff legacy-entitlement ingestion tool feeding the G10
	// retirement view (routes_legacy.go).
	{"POST", "/api/v1/webhooks/instant-rails", func(d *deps) http.HandlerFunc { return d.instantRailWebhook }},
	{"POST", "/api/v1/ops/legacy-ingest", func(d *deps) http.HandlerFunc { return d.legacyIngest }},
	// --- Wave 13 Track C: NDPA + VAPT ---
	// R3 PenCas delegated functions (staff): employer-code generation,
	// multiple-PIN + manual-NIN resolution — fail-closed 503
	// RAIL_UNCONFIGURED when PenCas is not configured (routes_pencas.go).
	{"POST", "/api/v1/pencom/pencas/employer-code", func(d *deps) http.HandlerFunc { return d.penCasEmployerCode }},
	{"POST", "/api/v1/pencom/pencas/resolve-multiple-pin", func(d *deps) http.HandlerFunc { return d.penCasResolveMultiplePIN }},
	{"POST", "/api/v1/pencom/pencas/resolve-manual-nin", func(d *deps) http.HandlerFunc { return d.penCasResolveManualNIN }},
	// NDPA 2023 + GAID 2025 register + PenCom Revised ICT Guidelines VAPT
	// evidence pack (staff; routes_dataprotection.go). GET
	// /api/v1/compliance/pack is the consolidated board/PenCom pack.
	{"POST", "/api/v1/compliance/dpo", func(d *deps) http.HandlerFunc { return d.dpoAppoint }},
	{"GET", "/api/v1/compliance/dpo", func(d *deps) http.HandlerFunc { return d.dpoList }},
	{"POST", "/api/v1/compliance/dpia", func(d *deps) http.HandlerFunc { return d.dpiaRegister }},
	{"GET", "/api/v1/compliance/dpia", func(d *deps) http.HandlerFunc { return d.dpiaList }},
	{"POST", "/api/v1/compliance/dpia/{id}/approve", func(d *deps) http.HandlerFunc { return d.dpiaApprove }},
	{"POST", "/api/v1/compliance/processors", func(d *deps) http.HandlerFunc { return d.processorRegister }},
	{"GET", "/api/v1/compliance/processors", func(d *deps) http.HandlerFunc { return d.processorList }},
	{"POST", "/api/v1/compliance/audit-returns", func(d *deps) http.HandlerFunc { return d.auditReturnOpen }},
	{"GET", "/api/v1/compliance/audit-returns", func(d *deps) http.HandlerFunc { return d.auditReturnList }},
	{"POST", "/api/v1/compliance/audit-returns/{year}/submit", func(d *deps) http.HandlerFunc { return d.auditReturnSubmit }},
	{"POST", "/api/v1/compliance/breaches", func(d *deps) http.HandlerFunc { return d.breachOpen }},
	{"GET", "/api/v1/compliance/breaches", func(d *deps) http.HandlerFunc { return d.breachList }},
	{"POST", "/api/v1/compliance/breaches/{id}/notify-ndpc", func(d *deps) http.HandlerFunc { return d.breachNotifyNDPC }},
	{"POST", "/api/v1/compliance/breaches/{id}/notify-subjects", func(d *deps) http.HandlerFunc { return d.breachNotifySubjects }},
	{"POST", "/api/v1/compliance/breaches/{id}/close", func(d *deps) http.HandlerFunc { return d.breachClose }},
	{"POST", "/api/v1/compliance/vapt", func(d *deps) http.HandlerFunc { return d.vaptRegister }},
	{"GET", "/api/v1/compliance/vapt", func(d *deps) http.HandlerFunc { return d.vaptList }},
	{"POST", "/api/v1/compliance/vapt/{id}/report-pencom", func(d *deps) http.HandlerFunc { return d.vaptReportPencom }},
	{"GET", "/api/v1/compliance/pack", func(d *deps) http.HandlerFunc { return d.compliancePack }},
	// Wave 13 Track C annual audit-return + VAPT cadence reminder
	// (scheduler cron SCHED_DP_AUDIT_RETURN, Mar 1 07:03; job handler in
	// jobs.go).
	{"POST", "/api/v1/jobs/dp-annual-reminder", func(d *deps) http.HandlerFunc { return d.jobDPAnnualReminder }},
	// --- end Wave 13 Track C ---
	// --- Wave 13 Track A: e-sign ---
	// Digital agreement execution (R1 PenCom digitalisation circular
	// PenCom/INSP/CIR/Surv/2026/927): OTP-gated signing sessions, executed
	// documents frozen with a cryptographic hash chain, freeze evidence
	// (routes_esign.go). Member subjects self-serve via OwnsRSA;
	// benefit_claim/onboarding subjects are staff-gated.
	{"POST", "/api/v1/esign/sessions", func(d *deps) http.HandlerFunc { return d.esignCreateSession }},
	{"POST", "/api/v1/esign/sessions/{id}/sign", func(d *deps) http.HandlerFunc { return d.esignSignSession }},
	{"GET", "/api/v1/esign/sessions/{id}", func(d *deps) http.HandlerFunc { return d.esignGetSession }},
	{"GET", "/api/v1/documents/{id}/freeze-evidence", func(d *deps) http.HandlerFunc { return d.esignFreezeEvidence }},
	// --- end Wave 13 Track A: e-sign ---
	// --- Wave 13 Track D: autopay + activation ---
	// Standing micro-debit (autopay) self-service (member OwnsRSA or
	// staff; see routes_autopay.go) plus the two scheduler job triggers
	// (staff-gated; see the Wave 13 Track D block in jobs.go).
	{"POST", "/api/v1/members/{id}/autopay-plans", func(d *deps) http.HandlerFunc { return d.autopayPlanCreate }},
	{"GET", "/api/v1/members/{id}/autopay-plans", func(d *deps) http.HandlerFunc { return d.autopayPlanList }},
	{"POST", "/api/v1/autopay-plans/{planId}/pause", func(d *deps) http.HandlerFunc { return d.autopayPlanPause }},
	{"POST", "/api/v1/autopay-plans/{planId}/resume", func(d *deps) http.HandlerFunc { return d.autopayPlanResume }},
	{"POST", "/api/v1/autopay-plans/{planId}/cancel", func(d *deps) http.HandlerFunc { return d.autopayPlanCancel }},
	{"POST", "/api/v1/jobs/autopay-run", func(d *deps) http.HandlerFunc { return d.jobAutopayRun }},
	{"POST", "/api/v1/jobs/ppp-activation-sweep", func(d *deps) http.HandlerFunc { return d.jobPPPActivationSweep }},
	// --- end Wave 13 Track D: autopay + activation ---
	// --- Wave 13 Track B: PPP + child RSA ---
	// PPP 24h contingent-withdrawal payout SLA (PenCom officials, Oct
	// 2026): initiate (stamps requested_at/due_at), staff MarkPaid
	// settles the clock, and the live SLA report surfaces on-time/late
	// settlements, open breaches and average payout hours. Child RSA:
	// under-18 RSAs registered by an ACTIVE adult guardian with recorded
	// consent (routes_ppp.go).
	{"POST", "/api/v1/members/{id}/micropension/withdrawals", func(d *deps) http.HandlerFunc { return d.microWithdraw }},
	{"POST", "/api/v1/micropension/withdrawals/{id}/paid", func(d *deps) http.HandlerFunc { return d.microMarkPaid }},
	{"GET", "/api/v1/micropension/sla-report", func(d *deps) http.HandlerFunc { return d.microSLAReport }},
	{"POST", "/api/v1/members/child-rsa", func(d *deps) http.HandlerFunc { return d.childRSAOpen }},
	{"GET", "/api/v1/members/{id}/guardian-children", func(d *deps) http.HandlerFunc { return d.guardianChildren }},
	// --- end Wave 13 Track B: PPP + child RSA ---
	// --- Wave 13 Track E: migration + benefits SLA ---
	// M&A book-migration suite (staff; routes_migration.go): batch
	// staging with all-or-nothing validation, dual-controlled apply,
	// dual-running source->platform mapping lookup, and dual-controlled
	// RSA merge decisions (execute emits the ledger posting instruction
	// the job layer posts later — mapping-level merge design).
	{"POST", "/api/v1/migration/batches", func(d *deps) http.HandlerFunc { return d.migrationCreateBatch }},
	{"GET", "/api/v1/migration/batches", func(d *deps) http.HandlerFunc { return d.migrationListBatches }},
	{"GET", "/api/v1/migration/batches/{id}", func(d *deps) http.HandlerFunc { return d.migrationGetBatch }},
	{"POST", "/api/v1/migration/batches/{id}/rows", func(d *deps) http.HandlerFunc { return d.migrationAddRows }},
	{"POST", "/api/v1/migration/batches/{id}/apply", func(d *deps) http.HandlerFunc { return d.migrationApplyBatch }},
	{"GET", "/api/v1/migration/map", func(d *deps) http.HandlerFunc { return d.migrationMapLookup }},
	{"POST", "/api/v1/migration/merges", func(d *deps) http.HandlerFunc { return d.migrationProposeMerge }},
	{"GET", "/api/v1/migration/merges", func(d *deps) http.HandlerFunc { return d.migrationListMerges }},
	{"POST", "/api/v1/migration/merges/{id}/approve", func(d *deps) http.HandlerFunc { return d.migrationApproveMerge }},
	{"POST", "/api/v1/migration/merges/{id}/reject", func(d *deps) http.HandlerFunc { return d.migrationRejectMerge }},
	{"POST", "/api/v1/migration/merges/{id}/execute", func(d *deps) http.HandlerFunc { return d.migrationExecuteMerge }},
	// C4: PenCom 48-hour benefits-processing SLA report, read-computed
	// over the tenant's benefit-claim snapshots (BENEFIT_SLA_HOURS
	// override, default 48h; boundary exactly 48h = WITHIN).
	{"GET", "/api/v1/reports/benefits-sla", func(d *deps) http.HandlerFunc { return d.benefitsSLAReport }},
	// --- end Wave 13 Track E ---
	// --- Wave 13 Track F: annuity + autopay ---
	// C3 retirement-income marketplace (routes_annuity.go): the
	// staff-maintained annuity quote register + member-facing comparison
	// (always illustrative), the programmed-withdrawal autopay payout
	// calendars (member OwnsRSA or staff), and the daily scheduler job
	// trigger (staff-gated; see the Wave 13 Track F block in jobs.go).
	{"POST", "/api/v1/annuity/quotes", func(d *deps) http.HandlerFunc { return d.annuityQuoteCreate }},
	{"GET", "/api/v1/annuity/quotes", func(d *deps) http.HandlerFunc { return d.annuityQuoteList }},
	{"POST", "/api/v1/annuity/quotes/{id}/withdraw", func(d *deps) http.HandlerFunc { return d.annuityQuoteWithdraw }},
	{"GET", "/api/v1/members/{id}/annuity-comparison", func(d *deps) http.HandlerFunc { return d.annuityComparison }},
	{"POST", "/api/v1/members/{id}/withdrawal-schedules", func(d *deps) http.HandlerFunc { return d.withdrawalScheduleCreate }},
	{"GET", "/api/v1/members/{id}/withdrawal-schedules", func(d *deps) http.HandlerFunc { return d.withdrawalScheduleList }},
	{"POST", "/api/v1/withdrawal-schedules/{id}/pause", func(d *deps) http.HandlerFunc { return d.withdrawalSchedulePause }},
	{"POST", "/api/v1/withdrawal-schedules/{id}/resume", func(d *deps) http.HandlerFunc { return d.withdrawalScheduleResume }},
	{"POST", "/api/v1/withdrawal-schedules/{id}/cancel", func(d *deps) http.HandlerFunc { return d.withdrawalScheduleCancel }},
	{"POST", "/api/v1/jobs/autopay-calendar-run", func(d *deps) http.HandlerFunc { return d.jobAutopayCalendarRun }},
	// --- end Wave 13 Track F: annuity + autopay ---
	// --- Wave 14 Track B: e-sign expiry job ---
	// Daily e-sign OTP-session expiry sweep trigger (staff-gated; see the
	// Wave 14 Track B block in jobs.go and SCHED_ESIGN_EXPIRE in
	// cmd/scheduler — daily 07:17).
	{"POST", "/api/v1/jobs/esign-expire", func(d *deps) http.HandlerFunc { return d.jobESignExpire }},
	// Wave 30 (Track B): KYC/KYB event-trigger framework — consolidated
	// member verification status, the staff trigger queue, and the two
	// scheduled sweeps (registered in cmd/scheduler as
	// verification-doc-expiry / kyb-rescreen).
	{"GET", "/api/v1/members/{id}/verification/status", func(d *deps) http.HandlerFunc { return d.verificationStatus }},
	{"GET", "/api/v1/ops/verification/triggers", func(d *deps) http.HandlerFunc { return d.opsTriggersList }},
	{"POST", "/api/v1/ops/verification/triggers/{id}/ack", func(d *deps) http.HandlerFunc { return d.opsTriggerAck }},
	{"POST", "/api/v1/jobs/verification-doc-expiry", func(d *deps) http.HandlerFunc { return d.jobVerificationDocExpiry }},
	{"POST", "/api/v1/jobs/kyb-rescreen", func(d *deps) http.HandlerFunc { return d.jobKYBRescreen }},
	// --- end Wave 30 (Track B) ---
	{"POST", "/api/v1/jobs/tb-parity", func(d *deps) http.HandlerFunc { return d.jobTBParity }},
	// --- Wave 27: TigerBeetle dual-control evidence export (AC-05) ---
	{"POST", "/api/v1/jobs/tb-evidence-export/request", func(d *deps) http.HandlerFunc { return d.jobTBEvidenceExportRequest }},
	{"POST", "/api/v1/jobs/tb-evidence-export/{id}/approve", func(d *deps) http.HandlerFunc { return d.jobTBEvidenceExportApprove }},
	{"GET", "/api/v1/jobs/tb-evidence-export/{id}", func(d *deps) http.HandlerFunc { return d.jobTBEvidenceExportGet }},
	// --- end Wave 27: TigerBeetle dual-control evidence export (AC-05) ---
	// --- end Wave 14 Track B: e-sign expiry job ---
	// --- Wave 15 Track A: RBBRFA ---
	// Retirement Benefits Bond Redemption Fund Account (routes_rbbrfa.go):
	// one bond fund per employer, allocations in (idempotent by ref),
	// redemptions out paying accrued-rights grants (fail-closed on
	// insufficient balance), funded-ratio reporting vs the outstanding
	// accrued liability (LiabilitySource seam — null + "unverified" until
	// Track B wires internal/accrued) and the PenCom-style quarterly
	// report. All routes are staff-only.
	{"POST", "/api/v1/bond-funds", func(d *deps) http.HandlerFunc { return d.bondFundOpen }},
	{"GET", "/api/v1/bond-funds", func(d *deps) http.HandlerFunc { return d.bondFundList }},
	{"GET", "/api/v1/bond-funds/{employerId}", func(d *deps) http.HandlerFunc { return d.bondFundStatus }},
	{"POST", "/api/v1/bond-funds/{employerId}/allocations", func(d *deps) http.HandlerFunc { return d.bondFundAllocate }},
	{"POST", "/api/v1/bond-funds/{employerId}/redemptions", func(d *deps) http.HandlerFunc { return d.bondFundRedeem }},
	{"GET", "/api/v1/bond-funds/{employerId}/report", func(d *deps) http.HandlerFunc { return d.bondFundReport }},
	// --- end Wave 15 Track A: RBBRFA ---
	// --- Wave 15 Track B: accrued rights ---
	// Accrued-rights actuarial valuation (staff; routes_accrued.go):
	// parametric ASSUMED-MODEL present-value runs over explicit member
	// batches (fed by the legacy ingestion books), dual-control
	// COMPUTED->REVIEWED->SUBMITTED lifecycle (reviewer != computer),
	// redemption hook netting the RBBRFA Outstanding liability seam down,
	// and the bond-documentation CSV export. Every response carries
	// actuarial_review_required=true.
	{"POST", "/api/v1/accrued/valuations", func(d *deps) http.HandlerFunc { return d.accruedValuationCreate }},
	{"GET", "/api/v1/accrued/valuations", func(d *deps) http.HandlerFunc { return d.accruedValuationList }},
	{"GET", "/api/v1/accrued/valuations/{id}", func(d *deps) http.HandlerFunc { return d.accruedValuationGet }},
	{"POST", "/api/v1/accrued/valuations/{id}/review", func(d *deps) http.HandlerFunc { return d.accruedValuationReview }},
	{"POST", "/api/v1/accrued/valuations/{id}/submit", func(d *deps) http.HandlerFunc { return d.accruedValuationSubmit }},
	{"POST", "/api/v1/accrued/valuations/{id}/redeem", func(d *deps) http.HandlerFunc { return d.accruedValuationRedeem }},
	{"GET", "/api/v1/accrued/valuations/{id}/export", func(d *deps) http.HandlerFunc { return d.accruedValuationExport }},
	{"GET", "/api/v1/accrued/outstanding", func(d *deps) http.HandlerFunc { return d.accruedOutstanding }},
	// --- end Wave 15 Track B: accrued rights ---
	// --- Wave 15 Track C: ISPO ---
	// Irrevocable Standing Payment Order surface (routes_ispo.go): the
	// staff instrument register (one ACTIVE per employer — registration
	// supersedes/revokes the prior), suspend/revoke lifecycle, deduction
	// execution (ledger-posted, idempotent refs), the dual-controlled
	// waiver (waver != registrar, reason required), the employer
	// compliance report, and the daily generation-job trigger (staff-
	// gated; see the Wave 15 Track C block in jobs.go and
	// SCHED_ISPO_DEDUCTIONS in cmd/scheduler — daily 07:31).
	{"POST", "/api/v1/ispo/instruments", func(d *deps) http.HandlerFunc { return d.ispoRegisterInstrument }},
	{"GET", "/api/v1/ispo/instruments", func(d *deps) http.HandlerFunc { return d.ispoListInstruments }},
	{"POST", "/api/v1/ispo/instruments/{id}/suspend", func(d *deps) http.HandlerFunc { return d.ispoSuspendInstrument }},
	{"POST", "/api/v1/ispo/instruments/{id}/revoke", func(d *deps) http.HandlerFunc { return d.ispoRevokeInstrument }},
	{"POST", "/api/v1/ispo/deductions/{instrumentId}/{period}/execute", func(d *deps) http.HandlerFunc { return d.ispoExecuteDeduction }},
	{"POST", "/api/v1/ispo/deductions/{instrumentId}/{period}/waive", func(d *deps) http.HandlerFunc { return d.ispoWaiveDeduction }},
	{"GET", "/api/v1/ispo/compliance", func(d *deps) http.HandlerFunc { return d.ispoComplianceReport }},
	{"POST", "/api/v1/jobs/ispo-generate", func(d *deps) http.HandlerFunc { return d.jobISPOGenerate }},
	// --- end Wave 15 Track C: ISPO ---
	// --- Wave 18: Mojaloop DFSP connector (routes_mojaloop.go) ---
	// Hub-facing FSPIOP endpoints (public mount, JWS-seam-verified in
	// the handler): party lookup, fee quote, inbound transfer, and the
	// hub's transfer callback.
	{"GET", "/api/v1/mojaloop/parties/{idType}/{id}", func(d *deps) http.HandlerFunc { return d.mojaloopLookupParty }},
	{"POST", "/api/v1/mojaloop/quotes", func(d *deps) http.HandlerFunc { return d.mojaloopQuote }},
	{"POST", "/api/v1/mojaloop/transfers", func(d *deps) http.HandlerFunc { return d.mojaloopReceiveTransfer }},
	{"PUT", "/api/v1/mojaloop/transfers/{id}", func(d *deps) http.HandlerFunc { return d.mojaloopTransferCallback }},
	// Staff: transfer status read + the dual-controlled benefit payout.
	{"GET", "/api/v1/mojaloop/transfers/{id}", func(d *deps) http.HandlerFunc { return d.mojaloopTransferStatus }},
	{"POST", "/api/v1/benefits/{id}/mojaloop-payout", func(d *deps) http.HandlerFunc { return d.mojaloopBenefitPayout }},
	// --- end Wave 18 ---
	// --- Wave 20: FSPIOP bulk transfers + transaction-requests
	// (routes_mojaloop_bulk.go). Hub-facing: public mount, JWS-seam-
	// verified in the handler. Member-facing: authenticated, member
	// acts on their OWN RSA (OwnsRSA), staff list-all.
	{"POST", "/api/v1/mojaloop/bulkTransfers", func(d *deps) http.HandlerFunc { return d.mojaloopReceiveBulkTransfer }},
	{"PUT", "/api/v1/mojaloop/bulkTransfers/{id}", func(d *deps) http.HandlerFunc { return d.mojaloopBulkCallback }},
	{"POST", "/api/v1/mojaloop/transactionRequests", func(d *deps) http.HandlerFunc { return d.mojaloopTxnRequestReceive }},
	{"PUT", "/api/v1/mojaloop/transactionRequests/{id}", func(d *deps) http.HandlerFunc { return d.mojaloopTxnRequestCallback }},
	{"GET", "/api/v1/mojaloop/transaction-requests", func(d *deps) http.HandlerFunc { return d.mojaloopListTxnRequests }},
	{"POST", "/api/v1/mojaloop/transaction-requests/{id}/approve", func(d *deps) http.HandlerFunc { return d.mojaloopApproveTxnRequest }},
	{"POST", "/api/v1/mojaloop/transaction-requests/{id}/decline", func(d *deps) http.HandlerFunc { return d.mojaloopDeclineTxnRequest }},
	// --- end Wave 20 ---
	// --- Wave 33 Track 1: multilingual voice/text pension advisor
	// (routes_advisor.go). Member acts on own RSA (OwnsRSA); staff must
	// pass member_id.
	{"POST", "/api/v1/advisor/chat", func(d *deps) http.HandlerFunc { return d.advisorChat }},
	{"POST", "/api/v1/advisor/voice", func(d *deps) http.HandlerFunc { return d.advisorVoice }},
	// --- Wave 33 Track 2: union-anchored group micropension
	// (routes_unions.go). Staff manage unions; members read their own
	// membership. /mine literal registered alongside {id} — the mux
	// resolves literals first.
	{"POST", "/api/v1/unions", func(d *deps) http.HandlerFunc { return d.coopCreateUnion }},
	{"GET", "/api/v1/unions", func(d *deps) http.HandlerFunc { return d.coopListUnions }},
	{"GET", "/api/v1/unions/mine", func(d *deps) http.HandlerFunc { return d.coopMine }},
	{"GET", "/api/v1/unions/{id}", func(d *deps) http.HandlerFunc { return d.coopGetUnion }},
	{"POST", "/api/v1/unions/{id}/members:bulk", func(d *deps) http.HandlerFunc { return d.coopBulkOnboard }},
	{"POST", "/api/v1/unions/{id}/debits:run", func(d *deps) http.HandlerFunc { return d.coopRunDebits }},
	{"GET", "/api/v1/unions/{id}/dashboard", func(d *deps) http.HandlerFunc { return d.coopDashboard }},
	// --- Wave 33 Track 3: proof of pension (routes_proof.go).
	// Member-scoped receipt reads + verification; staff chain audit +
	// backfill; solvency is authenticated-but-not-public (no PII).
	{"GET", "/api/v1/proof/receipts", func(d *deps) http.HandlerFunc { return d.proofReceipts }},
	{"POST", "/api/v1/proof/verify", func(d *deps) http.HandlerFunc { return d.proofVerify }},
	{"GET", "/api/v1/proof/allocation", func(d *deps) http.HandlerFunc { return d.proofAllocation }},
	{"GET", "/api/v1/solvency/{fundID}", func(d *deps) http.HandlerFunc { return d.proofSolvency }},
	{"GET", "/api/v1/proof/chain/verify", func(d *deps) http.HandlerFunc { return d.proofChainVerify }},
	{"POST", "/api/v1/proof/receipts:backfill", func(d *deps) http.HandlerFunc { return d.proofBackfill }},
	// --- Wave 33 Track 4: diaspora remittance-to-pension rail
	// (routes_diaspora.go). Staff-mediated ops; member consent on own
	// RSA; funding webhook is a public mount, HMAC-verified in the
	// handler (fail-closed when DIASPORA_FUNDING_WEBHOOK_SECRET unset).
	{"POST", "/api/v1/diaspora/sponsors", func(d *deps) http.HandlerFunc { return d.diasporaSponsorCreate }},
	{"GET", "/api/v1/diaspora/sponsors", func(d *deps) http.HandlerFunc { return d.diasporaSponsorList }},
	{"GET", "/api/v1/diaspora/sponsors/{id}", func(d *deps) http.HandlerFunc { return d.diasporaSponsorGet }},
	{"POST", "/api/v1/diaspora/sponsors/{id}/activate", func(d *deps) http.HandlerFunc { return d.diasporaSponsorActivate }},
	{"POST", "/api/v1/diaspora/sponsors/{id}/suspend", func(d *deps) http.HandlerFunc { return d.diasporaSponsorSuspend }},
	{"POST", "/api/v1/diaspora/links", func(d *deps) http.HandlerFunc { return d.diasporaLinkCreate }},
	{"POST", "/api/v1/diaspora/links/{id}/consent", func(d *deps) http.HandlerFunc { return d.diasporaLinkConsent }},
	{"POST", "/api/v1/diaspora/links/{id}/revoke", func(d *deps) http.HandlerFunc { return d.diasporaLinkRevoke }},
	{"POST", "/api/v1/diaspora/quotes", func(d *deps) http.HandlerFunc { return d.diasporaQuoteCreate }},
	{"POST", "/api/v1/diaspora/remittances", func(d *deps) http.HandlerFunc { return d.diasporaRemittanceCreate }},
	{"POST", "/api/v1/diaspora/webhooks/funded", func(d *deps) http.HandlerFunc { return d.diasporaFundingWebhook }},
	{"POST", "/api/v1/diaspora/remittances/{id}/refund", func(d *deps) http.HandlerFunc { return d.diasporaRemittanceRefund }},
	{"GET", "/api/v1/diaspora/remittances", func(d *deps) http.HandlerFunc { return d.diasporaRemittanceList }},
	{"POST", "/api/v1/diaspora/schedules", func(d *deps) http.HandlerFunc { return d.diasporaScheduleCreate }},
	{"GET", "/api/v1/diaspora/schedules", func(d *deps) http.HandlerFunc { return d.diasporaScheduleList }},
	{"POST", "/api/v1/diaspora/schedules/run", func(d *deps) http.HandlerFunc { return d.diasporaSchedulesRun }},
	{"GET", "/api/v1/diaspora/fx-status", func(d *deps) http.HandlerFunc { return d.diasporaFXStatus }},
	// --- Wave 33 Track 5: pension-score credit passport
	// (routes_creditscore.go). Member manages own consents and reads own
	// score; the partner pull is API-key-authed inside the handler +
	// consent-gated (fail-closed) — mounted public in memberPublicPath.
	{"POST", "/api/v1/credit-score/consents", func(d *deps) http.HandlerFunc { return d.creditScoreGrantConsent }},
	{"GET", "/api/v1/credit-score/consents", func(d *deps) http.HandlerFunc { return d.creditScoreListConsents }},
	{"POST", "/api/v1/credit-score/consents/{id}/revoke", func(d *deps) http.HandlerFunc { return d.creditScoreRevokeConsent }},
	{"GET", "/api/v1/credit-score/mine", func(d *deps) http.HandlerFunc { return d.creditScoreMine }},
	{"GET", "/api/v1/partner/credit-score/{rsaID}", func(d *deps) http.HandlerFunc { return d.creditScorePartnerPull }},
	// Wave 33 lead: weekly union micro-debit sweep (scheduler cron
	// SCHED_COOP_WEEKLY_DEBITS; per-union manual re-run stays on
	// /api/v1/unions/{id}/debits:run).
	{"POST", "/api/v1/jobs/coop-weekly-debits", func(d *deps) http.HandlerFunc { return d.jobCoopWeeklyDebits }},
	// --- end Wave 33 ---
}

// Routes returns the registered route table as "METHOD /path" strings for
// the OpenAPI contract test.
func Routes() []string {
	out := make([]string, 0, len(apiRoutes))
	for _, e := range apiRoutes {
		out = append(out, e.method+" "+e.pattern)
	}
	return out
}

// memberPublicPath is the anonymous access allowlist: vendor callbacks and
// public verification endpoints. Everything else requires a verified bearer
// token (strict mode) or falls back to dev-claims (AUTH_DEV_MODE).
func memberPublicPath(r *http.Request) bool {
	switch r.Method + " " + r.URL.Path {
	case "POST /api/v1/ussd/callback", // Africa's Talking vendor callback (INT-08)
		"POST /api/v1/statements/verify", // public statement QR verification (FR-501)
		"GET /api/v1/ekyc/health",        // eKYC sidecar health probe
		// Wave 10 (Track C): instant-rail settlement callback — public
		// mount, but every request is HMAC-signature-verified inside the
		// handler (unsigned/mis-signed → 401).
		"POST /api/v1/webhooks/instant-rails",
		// Wave 33 (Track 4): diaspora funding callback — same HMAC-verified
		// public-mount convention (X-Diaspora-Signature, fail-closed when
		// DIASPORA_FUNDING_WEBHOOK_SECRET is unset).
		"POST /api/v1/diaspora/webhooks/funded":
		return true
	}
	// Wave 33 (Track 5): partner credit-score pull — public mount because
	// partners hold API keys, not bearer tokens; the handler authenticates
	// the key (CREDITSCORE_PARTNER_KEYS, fail-closed 503 when unset) AND
	// enforces active member consent (403 CONSENT_REQUIRED otherwise).
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/partner/credit-score/") {
		return true
	}
	// Wave 18: Mojaloop hub-facing FSPIOP endpoints — public mount (the
	// hub cannot hold a bearer token), but every request is
	// JWS-signature-verified inside the handler via the engine seam
	// (fail-closed in hub mode; simulator-mode bypass logged at boot).
	// The staff GET /api/v1/mojaloop/transfers/{id} status read stays
	// authenticated (only PUT callbacks are hub-initiated).
	switch r.Method {
	case http.MethodGet:
		if strings.HasPrefix(r.URL.Path, "/api/v1/mojaloop/parties/") {
			return true
		}
	case http.MethodPost:
		switch r.URL.Path {
		case "/api/v1/mojaloop/quotes",
			"/api/v1/mojaloop/transfers",
			// Wave 20: hub-facing batch + request-to-pay intake (JWS-
			// verified in the handler). The member-facing
			// /transaction-requests* routes stay AUTHENTICATED.
			"/api/v1/mojaloop/bulkTransfers",
			"/api/v1/mojaloop/transactionRequests":
			return true
		}
	case http.MethodPut:
		if strings.HasPrefix(r.URL.Path, "/api/v1/mojaloop/transfers/") ||
			strings.HasPrefix(r.URL.Path, "/api/v1/mojaloop/bulkTransfers/") ||
			strings.HasPrefix(r.URL.Path, "/api/v1/mojaloop/transactionRequests/") {
			return true
		}
	}
	// Public geospatial reads (branch finder for unauthenticated channels).
	return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/geo/")
}

// handler builds the tenant-scoped API surface behind the Tranche 10
// security chain: security headers -> per-IP rate limit -> body cap ->
// verified-claims auth (fail-closed; dev-mode header bridge when
// AUTH_DEV_MODE=true) -> tenant enforcement. Health probes are added by
// httpsrv.New outside this chain.
func (d *deps) handler() http.Handler {
	mux := http.NewServeMux()
	for _, e := range apiRoutes {
		mux.HandleFunc(e.method+" "+e.pattern, e.handler(d))
	}
	var h http.Handler = mux
	h = d.authzMiddleware(h) // no-op passthrough unless Permify is configured
	h = httpsrv.Tenant(h)
	h = httpsrv.RequireAuth(d.authn, d.devMode, memberPublicPath)(h)
	// Public member self sign-up sits outside the tenant/auth chain: the
	// caller has no token yet, and the tenant is fixed server-side.
	outer := http.NewServeMux()
	outer.Handle("/", h)
	outer.HandleFunc("POST /api/v1/signup", d.signup)
	h = outer
	h = httpsrv.MaxBody(15 << 20)(h) // Gap-7: 10MB decoded upload cap + ~4/3 base64 inflation headroom (10MB decodes from ~13.3MB on the wire)
	h = httpsrv.RateLimit(100, 200)(h)
	h = httpsrv.SecurityHeaders(h)
	return h
}

// authzMiddleware is the single Permify choke point for STAFF
// authorization (Wave: Permify adoption, docs/PERMIFY.md). It is a
// passthrough unless PERMIFY_URL is set, so the default deployment and
// every existing test are byte-for-byte unchanged. In shadow mode it
// evaluates Permify alongside the in-process decision and logs
// divergences only; in enforce mode Permify's verdict is live with the
// class failure policy (reads fail open to in-process RBAC;
// approve/settle/move-money fail CLOSED on policy-plane errors).
// Member self-service routes are never classified here — they keep
// claim-based OwnsRSA checks.
func (d *deps) authzMiddleware(next http.Handler) http.Handler {
	if d.authz == nil || d.authzMode == "" || d.authzMode == permify.ModeInProcess {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perm, ent, class, ok := permifyRoute(r.Method, r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		claims := authn.ClaimsOf(r)
		if claims == nil { // public path; RequireAuth already applied
			next.ServeHTTP(w, r)
			return
		}
		if !d.permifyGate(w, r, claims, perm, ent, class) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// permifyGate evaluates ONE Permify decision for the staff identity in
// claims against ent, applying the shadow/passthrough/enforce contract of
// the middleware. It is shared by the route classifier (authzMiddleware)
// and by handlers whose resource ID only exists inside the request body
// (claimsfastPayoutGate for POST /api/v1/claimsfast/complete, which
// resolves the per-pack entity before paying out). Shadow mode computes
// the decision and logs divergences only — it never blocks; enforce mode
// applies Permify's verdict with the class failure policy (fail-closed
// classes deny with 503 AUTHZ_UNAVAILABLE on policy-plane errors, 403
// FORBIDDEN on plain denials). Returns false only when the request must
// stop (enforce-mode denial).
func (d *deps) permifyGate(w http.ResponseWriter, r *http.Request, claims *authn.Claims, perm string, ent permify.EntityRef, class permify.Class) bool {
	dec := d.authz.Authorize(r.Context(), claims, perm, ent, class, nil)
	if d.authzMode == permify.ModeShadow {
		inproc := permify.InProcessAuthorizer{}.Authorize(r.Context(), claims, perm, ent, class, nil)
		if dec.Allowed != inproc.Allowed || dec.Err != nil {
			log.Printf("member-svc: authz shadow %s %s (%s#%s %s): permify=%t source=%s inprocess=%t err=%v",
				r.Method, r.URL.Path, ent.Type, ent.ID, perm, dec.Allowed, dec.Source, inproc.Allowed, dec.Err)
		}
		return true
	}
	// enforce
	if !dec.Allowed {
		if dec.Err != nil && class.FailClosed() {
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "AUTHZ_UNAVAILABLE",
				errors.New("authorization policy plane unreachable; this endpoint class is fail-closed"))
			return false
		}
		httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
			fmt.Errorf("permify: %s on %s:%s denied", perm, ent.Type, ent.ID))
		return false
	}
	return true
}

// grantCreator best-effort records the Permify maker-checker creator
// relation (ent#creator@user:{actor}) when an approval resource is
// created (Wave 21). Never fails the request: the Syncer logs + audits
// failures and is a no-op when PERMIFY_URL is unset.
func (d *deps) grantCreator(r *http.Request, ent permify.EntityRef, actor string) {
	if d.syncer == nil {
		return
	}
	if err := d.syncer.GrantCreator(r.Context(), httpsrv.TenantOf(r), ent, actor); err != nil {
		log.Printf("member-svc: permify creator grant %s:%s for %s failed (best-effort, audited): %v",
			ent.Type, ent.ID, actor, err)
	}
}

// permifyRoute classifies the curated staff route families into a Permify
// permission, resource entity, and failure class. Everything else
// returns ok=false and keeps its existing in-handler checks — the
// middleware deliberately does NOT widen coverage silently (see the
// permission map in docs/PERMIFY.md).
func permifyRoute(method, path string) (perm string, ent permify.EntityRef, class permify.Class, ok bool) {
	switch {
	// Onboarding/KYC approval: maker-checker class.
	case method == http.MethodPost && strings.HasPrefix(path, "/api/v1/onboarding/") && strings.HasSuffix(path, "/approve"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/onboarding/"), "/approve")
		return "approve", permify.EntityRef{Type: "kyc_case", ID: id}, permify.ClassApprove, true
	// eKYC session decide/override (casemgmt KYC_REVIEW queue).
	case method == http.MethodPost && strings.HasPrefix(path, "/api/v1/ekyc/sessions/") && strings.HasSuffix(path, "/decide"):
		return "approve", permify.EntityRef{Type: "kyc_case", ID: pathID(path, "/api/v1/ekyc/sessions/", "/decide")}, permify.ClassApprove, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/v1/ekyc/sessions/") && strings.HasSuffix(path, "/override"):
		return "override", permify.EntityRef{Type: "kyc_case", ID: pathID(path, "/api/v1/ekyc/sessions/", "/override")}, permify.ClassApprove, true
	// Audit export: dual-control in code (primary), Permify gates the
	// role plane; treated as approval class (fail-closed).
	case method == http.MethodGet && path == "/api/v1/audit/export":
		return "export", permify.EntityRef{Type: "ledger_journal", ID: "journal"}, permify.ClassApprove, true
	// Payroll mutations move money; payroll reads fail open.
	case method == http.MethodPost && strings.HasPrefix(path, "/api/v1/payroll/"):
		id := "payroll"
		if strings.HasPrefix(path, "/api/v1/payroll/schedules/") && strings.HasSuffix(path, "/push") {
			id = pathID(path, "/api/v1/payroll/schedules/", "/push")
		}
		return "post", permify.EntityRef{Type: "payroll_batch", ID: id}, permify.ClassMoveMoney, true
	case method == http.MethodGet && strings.HasPrefix(path, "/api/v1/payroll/"):
		return "read", permify.EntityRef{Type: "payroll_batch", ID: "payroll"}, permify.ClassRead, true
	// Benefit claims: pack create/list stay FAMILY-level review/read —
	// no per-pack ID exists at open time (the pack is created by that
	// call) and list is family-wide by definition. POST
	// /api/v1/claimsfast/complete is deliberately NOT classified here:
	// the pack ID is not in the path (the body carries rsa_id + item), so
	// the per-pack move-money maker-checker runs inside the claimsComplete
	// handler (claimsfastPayoutGate), which resolves the pack via the same
	// tenant+RSA lookup Complete uses and checks
	// benefit_claim:{cf-NNNNNN}#payout — the ID the Wave-21 Syncer wrote
	// the creator tuple against at pack open (docs/PERMIFY.md).
	case method == http.MethodPost && path == "/api/v1/claimsfast/packs":
		return "review", permify.EntityRef{Type: "benefit_claim", ID: "claimsfast"}, permify.ClassRead, true
	case method == http.MethodGet && path == "/api/v1/claimsfast/packs":
		return "read", permify.EntityRef{Type: "benefit_claim", ID: "claimsfast"}, permify.ClassRead, true
	}
	return "", permify.EntityRef{}, permify.ClassRead, false
}

// pathID extracts the id segment between prefix and suffix; falls back
// to a family-level ID when the shape doesn't match.
func pathID(path, prefix, suffix string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if id == "" || id == path || strings.Contains(id, "/") {
		return strings.Trim(strings.TrimSuffix(strings.TrimPrefix(prefix, "/api/v1/"), "/"), "/")
	}
	return id
}

// createMember onboards a member: NIN verification (mandatory, FR-101) and
// optional BVN validation (FR-102) run through the provider facade before
// the registry record and ledger accounts are created.
func (d *deps) createMember(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FullName string `json:"full_name"`
		DOB      string `json:"dob"`
		Phone    string `json:"phone"`
		Email    string `json:"email"`
		NIN      string `json:"nin"`
		BVN      string `json:"bvn,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.FullName == "" || in.NIN == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("full_name and nin are required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	p := d.members.CreatePerson(tenant, in.FullName, in.DOB, in.Phone, in.Email)
	// Bind the member's phone so channel services (e.g. the WhatsApp
	// webhook) can resolve the sender to this member and their locale.
	// Write-through to Postgres when DATABASE_URL is set (Tranche 14); a
	// persistence failure is logged but does not fail onboarding — the
	// in-memory binding still serves this process.
	if err := d.prefs.LinkPhone(r.Context(), tenant, in.Phone, p.ID); err != nil {
		log.Printf("member-svc: prefs phone link for %s: %v", p.ID, err)
	}

	ninRec, dupOf, err := d.kyc.VerifyNIN(tenant, p.ID, in.NIN, in.FullName, in.DOB)
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "KYC_FAILED", err)
		return
	}
	var bvnVerified bool
	if in.BVN != "" {
		if _, _, err := d.kyc.ValidateBVN(tenant, p.ID, in.BVN, in.FullName, in.DOB, in.Phone); err != nil {
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "KYC_FAILED", err)
			return
		}
		bvnVerified = true
	}
	// Ledger accounts: one custody-cash asset per tenant, one RSA liability
	// per member (ErrAccountExist ignored — idempotent account creation).
	d.openMemberAccounts(tenant, p.ID)

	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "member.onboarded", EntityType: "person", EntityID: p.ID, After: map[string]any{"nin_token": ninRec.Token != "", "bvn": bvnVerified}})
	// Wave 30: member.registered auto-opens the basic eKYC verification
	// session (no active session ⇒ new session; trigger engine is
	// idempotent and never blocks onboarding).
	d.triggerMemberRegistered(tenant, p.ID)
	out := map[string]any{
		"member_id":    p.ID,
		"full_name":    p.FullName,
		"nin_verified": true,
		"bvn_verified": bvnVerified,
	}
	if dupOf != "" {
		out["duplicate_of"] = dupOf
	}
	httpsrv.WriteJSON(w, http.StatusCreated, out)
}

// maxAliveRetries is the I-Am-Alive retry cap: at most 3 failed attempts
// per member per rolling 24-hour window. The counter is in-memory
// (aliveTracker); a durable deployment should move it next to the KYC
// records (Postgres) — documented follow-up.
const maxAliveRetries = 3

// aliveRetryWindow is the retry-cap window (24h).
const aliveRetryWindow = 24 * time.Hour

// aliveRecord is the member-facing liveness status returned by
// GET /members/{id}/alive.
type aliveRecord struct {
	LastVerifiedAt time.Time `json:"last_verified_at"`
	NextDue        time.Time `json:"next_due"`
	Status         string    `json:"status"` // VERIFIED
}

// aliveTracker keeps the member-facing liveness status (for members who are
// not in the retiree register) and the per-member failed-attempt counters
// for the retry cap. Thread-safe; in-memory only.
type aliveTracker struct {
	mu      sync.Mutex
	records map[string]aliveRecord
	fails   map[string][]time.Time
}

func newAliveTracker() *aliveTracker {
	return &aliveTracker{records: map[string]aliveRecord{}, fails: map[string][]time.Time{}}
}

// retriesLeft prunes failures older than the window and returns how many
// failed attempts the member may still make (0 = capped).
func (t *aliveTracker) retriesLeft(memberID string, now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := t.fails[memberID][:0]
	for _, at := range t.fails[memberID] {
		if now.Sub(at) < aliveRetryWindow {
			kept = append(kept, at)
		}
	}
	t.fails[memberID] = kept
	left := maxAliveRetries - len(kept)
	if left < 0 {
		left = 0
	}
	return left
}

// recordFailure notes one failed attempt.
func (t *aliveTracker) recordFailure(memberID string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fails[memberID] = append(t.fails[memberID], now)
}

// markVerified records a successful verification for the status endpoint.
func (t *aliveTracker) markVerified(memberID string, at, nextDue time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.records[memberID] = aliveRecord{LastVerifiedAt: at, NextDue: nextDue, Status: "VERIFIED"}
}

// status returns the member's last successful verification.
func (t *aliveTracker) status(memberID string) (aliveRecord, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[memberID]
	return rec, ok
}

// submitAlive handles POST /api/v1/members/{id}/alive — the PWA I-Am-Alive
// check (FR-108). The selfie runs through the KYC provider facade with the
// IAM_ALIVE kind and regulator thresholds: score >= 0.80 verifies (200),
// 0.60-0.80 queues for manual review (202), < 0.60 fails (422) with the
// remaining retries. Explicit consent is required (NDPA, FR-106).
func (d *deps) submitAlive(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	var in struct {
		SelfieRef string `json:"selfie_ref"`
		Consent   bool   `json:"consent"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if !in.Consent {
		httpsrv.WriteError(w, http.StatusBadRequest, "CONSENT_REQUIRED",
			errors.New("explicit consent is required for liveness verification"))
		return
	}
	if in.SelfieRef == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("selfie_ref is required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	now := time.Now().UTC()

	// Retry cap: 3 failed attempts per member per rolling 24h.
	if left := d.alive.retriesLeft(id, now); left <= 0 {
		httpsrv.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
			"status": "FAILED", "retries_left": 0,
			"error": "retry cap reached; try again after 24 hours",
		})
		return
	}
	d.kyc.RecordConsent(tenant, id, "IAM_ALIVE", "alive-v1", true)
	chk, err := d.kyc.SubmitLiveness(tenant, id, kyc.KindIAmAlive, in.SelfieRef)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, kyc.ErrRetryCapExceeded) {
			status = http.StatusTooManyRequests
		}
		httpsrv.WriteError(w, status, "LIVENESS_FAILED", err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "member.alive.submitted",
		EntityType: "liveness", EntityID: chk.ID,
		After: map[string]any{"member_id": id, "status": string(chk.Status), "score": chk.Score}})

	switch chk.Status {
	case kyc.StatusPassed:
		// Retiree register semantics (FR-108): reset the 12-month clock.
		// Members who are not (yet) retirees still get the KYC record and a
		// 12-month next-due date.
		nextDue := now.AddDate(1, 0, 0)
		if d.retirees.RecordLiveness(id, now) {
			if rt, ok := d.retirees.Get(id); ok {
				nextDue = rt.NextLivenessDue
			}
		}
		d.alive.markVerified(id, now, nextDue)
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
			"status": "VERIFIED", "next_due": nextDue, "score": chk.Score,
		})
	case kyc.StatusManualReview:
		httpsrv.WriteJSON(w, http.StatusAccepted, map[string]any{
			"status": "MANUAL_REVIEW", "check_id": chk.ID, "score": chk.Score,
		})
	default: // StatusFailed
		d.alive.recordFailure(id, now)
		httpsrv.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"status": "FAILED", "retries_left": d.alive.retriesLeft(id, now), "score": chk.Score,
		})
	}
}

// aliveStatus handles GET /api/v1/members/{id}/alive: the member's last
// successful I-Am-Alive verification and the next due date (404 when the
// member has never verified).
func (d *deps) aliveStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	rec, ok := d.alive.status(id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NEVER_VERIFIED",
			errors.New("member has no successful liveness verification"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, rec)
}

// setLocale handles PUT /api/v1/members/{id}/locale: stores the member's
// preferred locale (REG-06) for app and channel (WhatsApp/USSD) replies.
func (d *deps) setLocale(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	var in struct {
		Locale string `json:"locale"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	loc := i18n.Locale(in.Locale)
	if !prefs.Supported(loc) {
		httpsrv.WriteError(w, http.StatusBadRequest, "UNSUPPORTED_LOCALE",
			errors.New("locale must be one of en, yo, ha, ig, pcm-NG"))
		return
	}
	if err := d.prefs.Set(r.Context(), httpsrv.TenantOf(r), id, loc); err != nil {
		httpsrv.WriteError(w, http.StatusInternalServerError, "PREFS_FAILED", err)
		return
	}
	d.audit.Append(audit.Record{TenantID: httpsrv.TenantOf(r), Actor: "member-svc", Action: "member.locale.set",
		EntityType: "person", EntityID: id, After: map[string]any{"locale": string(loc)}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"member_id": id, "locale": string(loc)})
}

// getLocale handles GET /api/v1/members/{id}/locale (defaults to English).
func (d *deps) getLocale(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"member_id": id, "locale": string(d.prefs.Get(r.Context(), httpsrv.TenantOf(r), id))})
}

// balance returns the member's RSA balance from the ledger (integer kobo).
func (d *deps) balance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	bal := d.ledger.Balance(rsaAccount(id))
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"member_id":     id,
		"balance_kobo":  bal,
		"balance_naira": bal.Naira(),
	})
}

// uploadContributions ingests an employer CSV schedule:
//
//	rsa_pin,gross_kobo[,voluntary_kobo[,is_ppp[,received_kobo]]]
//
// rsa_pin is the member ID in this deployment. The optional received_kobo
// column represents the custodian remittance for that line; the schedule is
// reconciled against those receipts (recon.Engine) and only auto-matched
// lines post to the ledger — mismatches land in the exception queue.
func (d *deps) uploadContributions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	employer := r.URL.Query().Get("employer")
	if employer == "" {
		employer = "employer-self"
	}
	period := r.URL.Query().Get("period")
	validatePIN := func(pin string) bool {
		_, ok := d.members.Person(pin)
		return ok
	}
	sched, perr := contribution.ParseCSV(tenant, employer, period, bytes.NewReader(body), validatePIN)
	if sched == nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "PARSE_FAILED", perr)
		return
	}
	if perr != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "SCHEDULE_INVALID", perr)
		return
	}

	receipts, err := receiptsFromCSV(tenant, employer, body)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "RECEIPT_PARSE_FAILED", err)
		return
	}
	// Wave-2 money path: resolutions and suspense funding move real cash in
	// the ledger (idempotent attach; the engine is a process singleton).
	// Wave 19: attach the switchable backend so postings hit the primary.
	if d.ledger != nil {
		d.recon.AttachLedger(d.moneyLedger(), rsaAccount)
	}
	res := d.recon.Reconcile(sched, receipts)

	// Tranche 20: new recon breaks auto-open OPERATIONS-queue cases so
	// unmatched contributions get SLA-tracked investigation, not just a
	// passive exception list.
	// Only this run's exceptions: walking every tenant exception re-opened a
	// duplicate case for each older break on every upload (NoDedup).
	if res.ExceptionCnt > 0 && d.cases != nil {
		raised := make(map[string]bool, len(res.ExceptionIDs))
		for _, id := range res.ExceptionIDs {
			raised[id] = true
		}
		for _, ex := range d.recon.Exceptions(tenant) {
			if !raised[ex.ID] {
				continue
			}
			diff := int64(ex.Expected) - int64(ex.Received)
			if diff < 0 {
				diff = -diff
			}
			if _, _, err := d.cases.OpenReconBreak(tenant, ex.ID, employer, diff); err != nil {
				log.Printf("casemgmt: recon auto-case failed: %v", err)
			}
		}
	}

	// Wave-2: fund the real suspense ledger account with the received cash
	// behind this run's exceptions (custody-cash -> suspense) BEFORE any
	// member line posts, so a failure leaves the journal consistent.
	if err := d.fundSuspenseForExceptions(tenant, res); err != nil {
		httpsrv.WriteError(w, http.StatusInternalServerError, "SUSPENSE_FUND_FAILED", err)
		return
	}

	// Post auto-matched lines (exact PIN + amount) to the ledger and
	// unitize (FR-304). Postings are idempotent on a deterministic
	// reference per tenant/employer/period/PIN/amount: a re-upload of the
	// same line is a no-op (no double cash, no double units).
	byPIN := map[string]money.Kobo{}
	for _, rc := range receipts {
		byPIN[rc.RSAPIN] = rc.Amount
	}
	existing := ledgerReferences(d.ledger, "contrib:")
	now := time.Now().UTC()
	var posted money.Kobo
	var unitsTotal money.Unit
	matched := 0
	duplicates := 0
	navMissing := []string{}
	for _, line := range sched.Lines {
		amt, ok := byPIN[line.RSAPIN]
		if !ok || amt != line.Total() {
			continue // recon raised an exception for this line
		}
		ref := contributionRef(tenant, employer, period, line.RSAPIN, line.Total())
		if existing[ref] {
			duplicates++
			continue
		}
		if _, err := d.moneyLedger().Post(tenant, "contribution "+period, ref, []ledger.Posting{
			{AccountID: "custody-cash", Debit: line.Total()},
			{AccountID: rsaAccount(line.RSAPIN), Credit: line.Total()},
		}); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "POST_FAILED", err)
			return
		}
		existing[ref] = true
		// Unit allocation at the member fund's latest NAV. Fail-closed on
		// missing NAV: cash stays posted but NO units are minted at a
		// guessed price — the line is flagged for ops review.
		p, _ := d.members.Person(line.RSAPIN)
		units, fundID, aerr := d.allocateContributionUnits(tenant, p, line, now)
		if aerr != nil {
			d.flagMissingNAV(tenant, employer, period, line, fundID, aerr)
			navMissing = append(navMissing, line.RSAPIN)
		} else {
			unitsTotal += units
		}
		matched++
		posted += line.Total()
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "contribution.posted", EntityType: "schedule", EntityID: employer + "/" + period, After: map[string]any{"lines": len(sched.Lines), "matched": matched, "posted_kobo": posted, "units": unitsTotal.String(), "duplicates": duplicates, "nav_missing": len(navMissing)}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"lines":           res.TotalLines,
		"auto_matched":    res.AutoMatched,
		"exceptions":      res.ExceptionCnt,
		"posted_lines":    matched,
		"posted_kobo":     posted,
		"duplicates":      duplicates,
		"units_allocated": unitsTotal.String(),
		"nav_missing":     navMissing,
		"auto_match_rate": res.AutoMatchRate(),
	})
}

// exceptions lists the tenant's open reconciliation exceptions.
func (d *deps) exceptions(w http.ResponseWriter, r *http.Request) {
	out := d.recon.Exceptions(httpsrv.TenantOf(r))
	if out == nil {
		out = []*recon.Exception{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, out)
}

// resolveException applies a maker-checker resolution to an open exception
// (§6.2). The resolver identity comes from the verified claims (X-Actor
// header only via the AUTH_DEV_MODE bridge).
func (d *deps) resolveException(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Resolution string `json:"resolution"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	switch in.Resolution {
	case "AUTO_MATCH", "RECLASSIFY", "REFUND":
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("resolution must be AUTO_MATCH, RECLASSIFY or REFUND"))
		return
	}
	id := r.PathValue("id")
	actor := authn.ActorOf(r)
	if actor == "" {
		actor = "ops-unknown"
	}
	// Wave-2 money path: resolutions post real double-entry movements
	// (suspense -> member RSA / custodian refund); the member-visible
	// credit only lands after the ledger posting succeeds. Wave 19: attach
	// the switchable backend so postings hit the primary.
	if d.ledger != nil {
		d.recon.AttachLedger(d.moneyLedger(), rsaAccount)
	}
	if err := d.recon.Resolve(id, in.Resolution, actor); err != nil {
		status := http.StatusConflict
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		httpsrv.WriteError(w, status, "RESOLVE_FAILED", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	var entries []string
	if ex, ok := d.recon.Exception(id); ok {
		entries = ex.LedgerEntries
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: actor, Action: "recon.exception.resolved",
		EntityType: "exception", EntityID: id, After: map[string]any{"resolution": in.Resolution, "ledger_entries": entries}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"id": id, "resolution": in.Resolution, "resolved_by": actor, "ledger_entries": entries,
	})
}

// statementJSON returns the member's statement payload with the
// HMAC verification code (FR-501); the closing balance is the live ledger
// balance for the member's RSA.
func (d *deps) statementJSON(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tenant := httpsrv.TenantOf(r)
	period := r.URL.Query().Get("period")
	if period == "" {
		period = time.Now().UTC().Format("2006-01")
	}
	// Wave-2 statement completeness: opening balance at period start,
	// per-fund unit holdings valued at the latest NAV, and the period's
	// ledger-derived transactions with running balances (buildStatement is
	// the shared core with the batch statements-generate job).
	payload, err := d.buildStatement(tenant, id, period)
	if err != nil {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "statement.generated",
		EntityType: "statement", EntityID: payload.ID})
	httpsrv.WriteJSON(w, http.StatusOK, payload)
}

// verifyStatement re-checks a statement verification code (QR round-trip,
// FR-501): callers present the RSA, period, closing balance and code.
func (d *deps) verifyStatement(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RSAID       string     `json:"rsa_id"`
		Period      string     `json:"period"`
		ClosingKobo money.Kobo `json:"closing_kobo"`
		Code        string     `json:"code"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	valid := statement.Verify(d.stmtSecret, httpsrv.TenantOf(r), in.RSAID, in.Period, in.ClosingKobo, in.Code)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]bool{"valid": valid})
}

// auditExport returns the tenant's hash-chained audit slice under dual
// control (two distinct verified staff identities) together with the chain
// integrity check (SC-02, §6.3).
//
// Approver identities come from verified claims, never raw headers:
//   - approver 1 is the caller (claims.Actor);
//   - approver 2 presents their own session token in X-Approver-2 (the
//     gateway only forwards that header when it verifies as a token);
//   - under AUTH_DEV_MODE the legacy X-Approver-1/2 header values are
//     reified into claims by the auth middleware instead.
func (d *deps) auditExport(w http.ResponseWriter, r *http.Request) {
	tenant := httpsrv.TenantOf(r)
	if q := strings.TrimSpace(r.URL.Query().Get("tenant")); q != "" && q != tenant {
		httpsrv.WriteError(w, http.StatusForbidden, "TENANT_MISMATCH",
			errors.New("query tenant does not match X-Tenant-ID"))
		return
	}
	a1, a2 := d.dualControlApprovers(r)
	events, err := d.audit.Export(tenant, a1, a2)
	if err != nil {
		httpsrv.WriteError(w, http.StatusForbidden, "DUAL_CONTROL_REQUIRED", err)
		return
	}
	if events == nil {
		events = []audit.Event{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant":      tenant,
		"count":       len(events),
		"events":      events,
		"chain_valid": d.audit.Verify() == nil,
		"approved_by": []string{a1, a2},
		"exported_at": time.Now().UTC(),
	})
}

// dualControlApprovers derives the two approver identities for auditExport
// from verified claims. Dev mode: claims already carry the legacy
// X-Approver-1/2 header values. Strict mode: approver 1 is the caller;
// approver 2's own session token rides in X-Approver-2 (forwarded by the
// gateway only when it verifies) and is re-verified here.
func (d *deps) dualControlApprovers(r *http.Request) (a1, a2 string) {
	cl := authn.ClaimsOf(r)
	if cl == nil {
		return "", ""
	}
	a1, a2 = cl.Approver1, cl.Approver2
	if a1 == "" {
		a1 = cl.Actor
	}
	if a2 == "" && !d.devMode {
		if tok := strings.TrimSpace(r.Header.Get("X-Approver-2")); tok != "" {
			if c2, err := d.authn.VerifyClaims(tok); err == nil {
				a2 = c2.Actor
			}
		}
	}
	return a1, a2
}

// receiptsFromCSV builds custodian receipts from the optional 5th CSV
// column (received_kobo). Lines without the column are treated as fully
// remitted, so clean files auto-match end-to-end.
func receiptsFromCSV(tenantID, employerID string, body []byte) ([]recon.Receipt, error) {
	rd := csv.NewReader(bytes.NewReader(body))
	rd.TrimLeadingSpace = true
	rows, err := rd.ReadAll()
	if err != nil {
		return nil, err
	}
	var receipts []recon.Receipt
	for i, row := range rows {
		if len(row) < 2 {
			continue
		}
		if i == 0 && strings.EqualFold(strings.TrimSpace(row[0]), "rsa_pin") {
			continue
		}
		pin := strings.TrimSpace(row[0])
		amt := ""
		if len(row) > 4 {
			amt = strings.TrimSpace(row[4])
		}
		if amt == "" {
			// Full remittance: employee + employer + voluntary.
			gross, gerr := parseAmount(row[1])
			if gerr != nil {
				return nil, gerr
			}
			var vol money.Kobo
			if len(row) > 2 && strings.TrimSpace(row[2]) != "" {
				v, verr := parseAmount(row[2])
				if verr != nil {
					return nil, verr
				}
				vol = v
			}
			line := contribution.SplitLine(pin, gross, vol, false)
			receipts = append(receipts, recon.Receipt{
				ID: rcptID(i), TenantID: tenantID, EmployerID: employerID,
				RSAPIN: pin, Amount: line.Total(), Source: "CUSTODIAN",
			})
			continue
		}
		v, perr := parseAmount(amt)
		if perr != nil {
			return nil, perr
		}
		receipts = append(receipts, recon.Receipt{
			ID: rcptID(i), TenantID: tenantID, EmployerID: employerID,
			RSAPIN: pin, Amount: v, Source: "CUSTODIAN",
		})
	}
	return receipts, nil
}

func parseAmount(s string) (money.Kobo, error) {
	s = strings.TrimSpace(s)
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return money.Kobo(v), nil
	}
	return money.ParseKobo(s)
}

func rsaAccount(memberID string) string { return "member-rsa:" + memberID }

// --- Wave 16 Track B: ledger backend switch + TB gate (AC-05) ---

// moneyLedger returns the active ledger backend for money paths
// (Post/OpenAccount). Reads intentionally stay on d.ledger: in
// dual/tigerbeetle mode d.ledger IS the shadow the backend mirrors into,
// so Balance/Entries/TrialBalance and the ledgerReferences ref-scan
// idempotency keep working unchanged. The nil fallback keeps tests and
// dev flows that build deps with only the concrete engine behavior-
// identical (PostgresBackend).
func (d *deps) moneyLedger() ledgerswitch.Backend {
	if d.ledgerBackend != nil {
		return d.ledgerBackend
	}
	return ledgerswitch.PostgresBackend{Engine: d.ledger}
}

// newTBEngine constructs the TigerBeetle primary engine from the
// environment (TB_ADDRESSES / TB_CLUSTER_ID, internal/tbledger — Wave 16
// Track A). registry is the durable tb_account_map write-through
// (internal/store.TBAccountMapRepo), nil-safe. FAIL-CLOSED: an unset or
// unreachable cluster is an error, and ResolveBackend additionally
// rejects a nil engine — a TigerBeetle mode can never boot half-wired.
// The ctx-native *tbledger.Engine is bridged onto the switch's ctx-free
// TBEngine via ledgerswitch.AdaptTB.
var newTBEngine = func(registry tbledger.MappingStore) (ledgerswitch.TBEngine, error) {
	client, ok, err := tbledger.NewFromEnv()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("member-svc: LEDGER_BACKEND=dual|tigerbeetle requires TB_ADDRESSES (TigerBeetle cluster not configured)")
	}
	eng := tbledger.New(client)
	eng.AttachRegistry(registry)
	// Lead wiring (Wave 16): the live TB journal feeds the parity job
	// (Track C); *tbledger.Engine already satisfies TBJournalSource.
	SetTBJournalSource(eng)
	return ledgerswitch.AdaptTB(eng), nil
}

// resolveLedgerBackendFromEnv is the boot seam for the backend switch:
// it reads LEDGER_BACKEND (default postgres) and TB_GATE_EVIDENCE
// (default deploy/tb-gate-evidence.json), constructs the TigerBeetle
// primary only when a TB-backed mode is requested, and resolves the
// backend fail-closed via ledgerswitch.ResolveBackend. Factored out of
// main for the env-matrix boot test.
func resolveLedgerBackendFromEnv(pg *ledger.Ledger, newTB func() (ledgerswitch.TBEngine, error)) (ledgerswitch.Backend, error) {
	mode := httpsrv.Getenv("LEDGER_BACKEND", ledgerswitch.ModePostgres)
	var tb ledgerswitch.TBEngine
	switch ledgerswitch.NormalizeMode(mode) {
	case ledgerswitch.ModeTigerBeetle, ledgerswitch.ModeDual:
		tbEngine, err := newTB()
		if err != nil {
			return nil, fmt.Errorf("member-svc: LEDGER_BACKEND=%s: %w", mode, err)
		}
		tb = tbEngine
	}
	evidencePath := httpsrv.Getenv("TB_GATE_EVIDENCE", "deploy/tb-gate-evidence.json")
	return ledgerswitch.ResolveBackend(mode, pg, tb, evidencePath)
}

// --- end Wave 16 Track B ---

// openMemberAccounts opens the tenant custody-cash asset account and the
// member's RSA liability account (idempotent; ErrAccountExist ignored).
// Shared by the direct create-member handler and the onboarding activation
// hook (FR-520).
func (d *deps) openMemberAccounts(tenant, memberID string) {
	_ = d.moneyLedger().OpenAccount(ledger.Account{ID: "custody-cash", TenantID: tenant, Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = d.moneyLedger().OpenAccount(ledger.Account{ID: rsaAccount(memberID), TenantID: tenant, Name: "RSA " + memberID, Type: ledger.Liability, Currency: "NGN"})
}

func rcptID(i int) string { return "rcpt-" + strconv.Itoa(i) }

func decode(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

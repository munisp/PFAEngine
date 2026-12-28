package main

// # --- Wave 33 Track 4: diaspora remittance-to-pension rail ---
// Handlers for the diaspora rail (engine: internal/diaspora.Rail;
// durability: internal/store.DiasporaRepo, db/migrations/0047_diaspora.sql).
// Diaspora sponsors abroad fund family RSAs in USD/GBP/EUR; the platform
// locks an FX quote, the external card/wire funding confirms via the
// HMAC-verified webhook, and settlement posts Dr diaspora-float / Cr
// member-rsa:{beneficiary} in NGN kobo under the deterministic reference
// diaspora:in:{remittanceID}.
//
// Auth (house authn on the verified claims; X-Actor* headers are honoured
// only via the AUTH_DEV_MODE bridge):
//   - sponsor register/activate/suspend, links, quotes, remittance
//     create/list/refund, schedules, fx-status, schedule run: STAFF
//     (requireStaff) — the rail is an ops-mediated product surface; there
//     is no public sponsor self-service API-key surface in the house
//     stack yet (a future sponsor portal would sit behind the gateway).
//   - consent grant/revoke: MEMBER — the beneficiary must own the RSA
//     (claims.OwnsRSA(link.beneficiary_rsa)); staff may also act for
//     assisted-service, attributed in the audit record.
//   - the funding webhook is PUBLIC but HMAC-SHA256 verified
//     (X-Diaspora-Signature: sha256=<hex HMAC of raw body> under
//     DIASPORA_FUNDING_WEBHOOK_SECRET); an unset secret fails closed
//     503, a bad signature is 401 — the same convention as the
//     instant-rail webhook (routes_webhooks.go).
//
// The lead wires the apiRoutes rows (single source of truth in main.go);
// wireDiaspora(db) constructs the engine + repo (nil-safe).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/diaspora"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/store"
)

var errDiasporaUnconfigured = errors.New("diaspora rail not configured")

// diasporaRailEngine / diasporaRailRepo are the package-level wiring the
// lead's main.go boot calls wireDiaspora to populate (kept here so this
// file owns its whole surface; tests set them directly).
var (
	diasporaRailEngine *diaspora.Rail
	diasporaRailRepo   *store.DiasporaRepo
)

// wireDiaspora constructs the diaspora rail engine + Postgres repo
// (nil-safe: a nil db runs in-memory), wires the FX provider from the
// environment (DIASPORA_FX_STATIC test/dev provider or DIASPORA_FX_URL;
// unset fails every quote closed with 503 FX_UNAVAILABLE) and the money
// backend via d.moneyLedger() (TigerBeetle-primary in dual mode).
func (d *deps) wireDiaspora(db *store.DB) {
	eng := diaspora.NewRail()
	repo := store.NewDiasporaRepo(db)
	eng.AttachRepo(repo)
	if p, ok := diaspora.FXProviderFromEnv(); ok {
		eng.SetFXProvider(p)
	}
	eng.SetLedger(d.moneyLedger())
	diasporaRailEngine = eng
	diasporaRailRepo = repo
}

// diasporaEng returns the wired rail or fails the request closed; the
// ledger sink is (re)wired per request so tests that build deps directly
// get the primary-routed backend exactly like boot.
func (d *deps) diasporaEng(w http.ResponseWriter) *diaspora.Rail {
	if diasporaRailEngine == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "DIASPORA_UNCONFIGURED", errDiasporaUnconfigured)
		return nil
	}
	if d.ledger != nil {
		diasporaRailEngine.SetLedger(d.moneyLedger())
	}
	return diasporaRailEngine
}

// diasporaEnsureRestored lazily rehydrates a tenant's rail state into
// the engine (idempotent per tenant; a restore failure retries on the
// next call, fail-loud in the logs).
func diasporaEnsureRestored(ctx context.Context, eng *diaspora.Rail, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: diaspora restore %s: %v", tenant, err)
	}
}

// diasporaWriteError maps engine errors onto HTTP statuses.
func diasporaWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, diaspora.ErrSponsorNotFound), errors.Is(err, diaspora.ErrLinkNotFound),
		errors.Is(err, diaspora.ErrRemittanceNotFound), errors.Is(err, diaspora.ErrQuoteNotFound),
		errors.Is(err, diaspora.ErrScheduleNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, diaspora.ErrFXUnavailable):
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "FX_UNAVAILABLE", err)
	case errors.Is(err, diaspora.ErrNoLedger):
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "LEDGER_UNCONFIGURED", err)
	case errors.Is(err, diaspora.ErrConsentNotGranted):
		httpsrv.WriteError(w, http.StatusConflict, "CONSENT_NOT_GRANTED", err)
	case errors.Is(err, diaspora.ErrSponsorNotActive):
		httpsrv.WriteError(w, http.StatusConflict, "SPONSOR_NOT_ACTIVE", err)
	case errors.Is(err, diaspora.ErrDuplicateLink):
		httpsrv.WriteError(w, http.StatusConflict, "DUPLICATE_LINK", err)
	case errors.Is(err, diaspora.ErrQuoteExpired):
		httpsrv.WriteError(w, http.StatusConflict, "QUOTE_EXPIRED", err)
	case errors.Is(err, diaspora.ErrQuoteUsed):
		httpsrv.WriteError(w, http.StatusConflict, "QUOTE_USED", err)
	case errors.Is(err, diaspora.ErrBadState):
		httpsrv.WriteError(w, http.StatusConflict, "CONFLICT", err)
	case errors.Is(err, diaspora.ErrBadCurrency), errors.Is(err, diaspora.ErrBadAmount),
		errors.Is(err, diaspora.ErrBadCadence):
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	default:
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "DIASPORA_REJECTED", err)
	}
}

// diasporaAudit mirrors one action into the WORM audit chain
// (best-effort; the route effect is the engine transition).
func (d *deps) diasporaAudit(tenant, actor, action, entityID string, after any) {
	if d.audit == nil {
		return
	}
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: actor, Action: action,
		EntityType: "diaspora", EntityID: entityID, After: after,
	})
}

// ---- sponsors ------------------------------------------------------------

// diasporaSponsorCreate handles POST /api/v1/diaspora/sponsors (staff) —
// ops intake of an abroad sponsor {full_name, country, email,
// id_doc_ref?}; the sponsor starts PENDING_VERIFICATION.
func (d *deps) diasporaSponsorCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	var in struct {
		FullName string `json:"full_name"`
		Country  string `json:"country"`
		Email    string `json:"email"`
		IDDocRef string `json:"id_doc_ref"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	sp, err := eng.RegisterSponsor(tenant, in.FullName, in.Country, in.Email, in.IDDocRef, time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), "diaspora.sponsor_registered", sp.ID, sp)
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"sponsor": sp})
}

// diasporaSponsorList handles GET /api/v1/diaspora/sponsors?status=
// (staff) — the ops queue, newest first.
func (d *deps) diasporaSponsorList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	sponsors := eng.Sponsors(tenant, strings.TrimSpace(r.URL.Query().Get("status")))
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"sponsors": sponsors})
}

// diasporaSponsorGet handles GET /api/v1/diaspora/sponsors/{id} (staff).
func (d *deps) diasporaSponsorGet(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	sp, ok := eng.Sponsor(tenant, r.PathValue("id"))
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", diaspora.ErrSponsorNotFound)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"sponsor": sp})
}

// diasporaSponsorTransition handles the staff activate/suspend actions.
func (d *deps) diasporaSponsorTransition(w http.ResponseWriter, r *http.Request, activate bool) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	diasporaEnsureRestored(r.Context(), eng, tenant)
	var sp diaspora.Sponsor
	var err error
	action := "diaspora.sponsor_suspended"
	if activate {
		sp, err = eng.ActivateSponsor(tenant, id)
		action = "diaspora.sponsor_activated"
	} else {
		sp, err = eng.SuspendSponsor(tenant, id)
	}
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), action, sp.ID, sp)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"sponsor": sp})
}

// diasporaSponsorActivate handles POST /api/v1/diaspora/sponsors/{id}/activate (staff).
func (d *deps) diasporaSponsorActivate(w http.ResponseWriter, r *http.Request) {
	d.diasporaSponsorTransition(w, r, true)
}

// diasporaSponsorSuspend handles POST /api/v1/diaspora/sponsors/{id}/suspend (staff).
func (d *deps) diasporaSponsorSuspend(w http.ResponseWriter, r *http.Request) {
	d.diasporaSponsorTransition(w, r, false)
}

// ---- consent links -------------------------------------------------------

// diasporaLinkCreate handles POST /api/v1/diaspora/links (staff, on the
// sponsor's instruction) {sponsor_id, beneficiary_rsa} — consent starts
// PENDING; the beneficiary grants it member-side.
func (d *deps) diasporaLinkCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	var in struct {
		SponsorID      string `json:"sponsor_id"`
		BeneficiaryRSA string `json:"beneficiary_rsa"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	l, err := eng.CreateLink(tenant, strings.TrimSpace(in.SponsorID), in.BeneficiaryRSA, time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), "diaspora.link_created", l.ID, l)
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"link": l})
}

// diasporaConsentTransition handles the member consent grant/revoke: the
// caller must be staff OR the beneficiary who owns the RSA
// (claims.OwnsRSA — an empty RSA scope fails closed).
func (d *deps) diasporaConsentTransition(w http.ResponseWriter, r *http.Request, grant bool) {
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	diasporaEnsureRestored(r.Context(), eng, tenant)
	l, ok := eng.Link(tenant, id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", diaspora.ErrLinkNotFound)
		return
	}
	cl := authn.ClaimsOf(r)
	if cl == nil || (!cl.HasStaffRole() && !cl.OwnsRSA(l.BeneficiaryRSA)) {
		httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
			errors.New("only the beneficiary (RSA owner) or staff may change consent"))
		return
	}
	var out diaspora.Link
	var err error
	action := "diaspora.consent_revoked"
	if grant {
		out, err = eng.GrantConsent(tenant, id, time.Now().UTC())
		action = "diaspora.consent_granted"
	} else {
		out, err = eng.RevokeConsent(tenant, id, time.Now().UTC())
	}
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), action, out.ID, out)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"link": out})
}

// diasporaLinkConsent handles POST /api/v1/diaspora/links/{id}/consent (member=beneficiary).
func (d *deps) diasporaLinkConsent(w http.ResponseWriter, r *http.Request) {
	d.diasporaConsentTransition(w, r, true)
}

// diasporaLinkRevoke handles POST /api/v1/diaspora/links/{id}/revoke (member=beneficiary).
func (d *deps) diasporaLinkRevoke(w http.ResponseWriter, r *http.Request) {
	d.diasporaConsentTransition(w, r, false)
}

// ---- quotes + remittances ------------------------------------------------

// diasporaQuoteCreate handles POST /api/v1/diaspora/quotes (staff)
// {currency, amount_cents} -> {quote_id, fx_rate_micros, ngn_kobo,
// expires_at}; 503 FX_UNAVAILABLE when no provider is configured.
func (d *deps) diasporaQuoteCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	var in struct {
		Currency    string `json:"currency"`
		AmountCents int64  `json:"amount_cents"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	q, err := eng.QuoteFX(r.Context(), tenant, in.Currency, in.AmountCents, time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"quote_id":       q.ID,
		"currency":       q.Currency,
		"amount_cents":   q.AmountCents,
		"fx_rate_micros": q.FXRateMicros,
		"ngn_kobo":       q.NGNKobo,
		"expires_at":     q.ExpiresAt,
	})
}

// diasporaRemittanceCreate handles POST /api/v1/diaspora/remittances
// (staff) {link_id, quote_id} -> INITIATED. Consent must be GRANTED
// (409 CONSENT_NOT_GRANTED) and the sponsor ACTIVE.
func (d *deps) diasporaRemittanceCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	var in struct {
		LinkID  string `json:"link_id"`
		QuoteID string `json:"quote_id"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	rem, err := eng.CreateRemittance(tenant, strings.TrimSpace(in.LinkID), strings.TrimSpace(in.QuoteID), time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), "diaspora.remittance_initiated", rem.ID, rem)
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"remittance": rem})
}

// diasporaFundingWebhook handles POST /api/v1/diaspora/webhooks/funded
// (PUBLIC, HMAC-verified): the card/wire funding callback confirming an
// INITIATED remittance is funded; settlement posts the ledger entry.
// Body: {"remittance_id": "dr-..."}. Idempotent: a replayed callback for
// a SETTLED row returns 200 with the row unchanged.
func (d *deps) diasporaFundingWebhook(w http.ResponseWriter, r *http.Request) {
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	secret := diaspora.FundingWebhookSecret()
	if len(secret) == 0 {
		// Fail closed: with no secret configured NO callback can be
		// verified, so none may be accepted.
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "WEBHOOK_UNCONFIGURED", diaspora.ErrWebhookUnconfigured)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		httpsrv.WriteError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", err)
		return
	}
	if !diaspora.VerifyFundingSignature(secret, body, r.Header.Get("X-Diaspora-Signature")) {
		httpsrv.WriteError(w, http.StatusUnauthorized, "BAD_SIGNATURE", diaspora.ErrBadSignature)
		return
	}
	var in struct {
		RemittanceID string `json:"remittance_id"`
	}
	if err := json.Unmarshal(body, &in); err != nil || strings.TrimSpace(in.RemittanceID) == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("remittance_id is required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	rem, err := eng.SettleFunded(r.Context(), tenant, strings.TrimSpace(in.RemittanceID), time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, "diaspora-webhook", "diaspora.remittance_settled", rem.ID, rem)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"remittance": rem})
}

// diasporaRemittanceRefund handles POST /api/v1/diaspora/remittances/{id}/refund
// (staff): posts the exact ledger reversal (REFUNDED). History is never
// rewritten — the refund is a compensating entry.
func (d *deps) diasporaRemittanceRefund(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	diasporaEnsureRestored(r.Context(), eng, tenant)
	rem, err := eng.RefundRemittance(tenant, id, time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), "diaspora.remittance_refunded", rem.ID, rem)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"remittance": rem})
}

// diasporaRemittanceList handles GET /api/v1/diaspora/remittances
// (staff) with optional status / sponsor_id filters, newest first.
func (d *deps) diasporaRemittanceList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	q := r.URL.Query()
	rems := eng.Remittances(tenant, strings.TrimSpace(q.Get("status")), strings.TrimSpace(q.Get("sponsor_id")))
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"remittances": rems})
}

// ---- schedules -----------------------------------------------------------

// diasporaScheduleCreate handles POST /api/v1/diaspora/schedules (staff)
// {link_id, currency, amount_cents, cadence, next_run} — a recurring
// standing remittance against a GRANTED link.
func (d *deps) diasporaScheduleCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	var in struct {
		LinkID      string `json:"link_id"`
		Currency    string `json:"currency"`
		AmountCents int64  `json:"amount_cents"`
		Cadence     string `json:"cadence"`
		NextRun     string `json:"next_run"` // YYYY-MM-DD
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	nextRun, err := time.Parse("2006-01-02", strings.TrimSpace(in.NextRun))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_DATE", errors.New("next_run must be YYYY-MM-DD"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	sc, err := eng.CreateSchedule(tenant, strings.TrimSpace(in.LinkID), in.Currency, in.AmountCents, in.Cadence, nextRun, time.Now().UTC())
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	d.diasporaAudit(tenant, actorOf(r), "diaspora.schedule_created", sc.ID, sc)
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"schedule": sc})
}

// diasporaScheduleList handles GET /api/v1/diaspora/schedules (staff).
func (d *deps) diasporaScheduleList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"schedules": eng.Schedules(tenant)})
}

// diasporaSchedulesRun handles POST /api/v1/diaspora/schedules/run
// (staff) {date?} — the ops/cron trigger for RunDueSchedules: fulfils
// every schedule due on or before the date (default: today), creating
// INITIATED remittance rows idempotently per (schedule, due date).
func (d *deps) diasporaSchedulesRun(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	today := time.Now().UTC()
	if raw := strings.TrimSpace(r.URL.Query().Get("date")); raw != "" {
		parsed, err := time.Parse("2006-01-02", raw)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_DATE", errors.New("date must be YYYY-MM-DD"))
			return
		}
		today = parsed
	}
	tenant := httpsrv.TenantOf(r)
	diasporaEnsureRestored(r.Context(), eng, tenant)
	created, err := eng.RunDueSchedules(r.Context(), tenant, today)
	if err != nil {
		diasporaWriteError(w, err)
		return
	}
	if len(created) > 0 {
		d.diasporaAudit(tenant, actorOf(r), "diaspora.schedules_run", tenant, map[string]any{
			"date": today.Format("2006-01-02"), "created": len(created),
		})
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"created": created, "date": today.Format("2006-01-02")})
}

// diasporaFXStatus handles GET /api/v1/diaspora/fx-status (staff) — the
// ops card: provider configured/unavailable, plus the fixed rates when
// the NON-PRODUCTION static provider is active.
func (d *deps) diasporaFXStatus(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.diasporaEng(w)
	if eng == nil {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, eng.FXStatus())
}

// --- end Wave 33 Track 4: diaspora remittance rail ---

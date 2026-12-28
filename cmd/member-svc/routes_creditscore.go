package main

// # --- Wave 33 Track 5: PENSION-SCORE CREDIT PASSPORT ---
// Consent-based 300-900 credit score derived from RSA contribution
// history (engine: internal/creditscore — the Go serve side mirroring
// ml/pension_score.py; durability: internal/store.CreditScoreRepo,
// db/migrations/0048_creditscore.sql; docs: docs/PENSION-SCORE.md).
//
// Surface:
//   POST /api/v1/credit-score/consents              member grants a partner
//   GET  /api/v1/credit-score/consents?rsa_id=      member lists own consents
//   POST /api/v1/credit-score/consents/{id}/revoke  member revokes
//   GET  /api/v1/credit-score/mine?rsa_id=          member's own score +
//                                                   per-factor explanation
//   GET  /api/v1/partner/credit-score/{rsaID}?scope=  B2B partner pull
//
// Auth: member routes are member self-service (OwnsRSA on the rsa_id —
// Wave-6 claim pattern, unknown linkage fails closed) or staff. The
// partner route authenticates via the CREDITSCORE_PARTNER_KEYS API-key
// seam (X-Partner-Id + X-Api-Key, constant-time compare, keys never
// logged) and is FAIL-CLOSED: env unset -> 503 PARTNER_AUTH_UNSET; bad
// key -> 401 PARTNER_AUTH_INVALID; no ACTIVE consent -> 403
// CONSENT_REQUIRED; consent narrower than the requested scope -> 403
// CONSENT_SCOPE_EXCEEDED. NOTE FOR INTEGRATION: the partner route must
// be mounted public in memberPublicPath (main.go) — partners hold API
// keys, not bearer tokens; the handler authenticates them itself
// (same pattern as the JWS-verified Mojaloop hub callbacks).
//
// Engine wiring: wireCreditScore (called from main.go) builds the
// engine over d.moneyLedger() and stores it in the package-level var
// below (this track owns no deps field); handlers re-attach the active
// money backend idempotently so tests can build deps directly.

import (
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/creditscore"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/store"
)

var (
	creditScoreMu     sync.RWMutex
	creditScoreEngine *creditscore.Engine
)

var errCreditScoreUnconfigured = errors.New("credit-score engine not configured")

// wireCreditScore builds the pension-score engine + repo (nil-safe: a
// nil *store.DB keeps the engine in in-memory mode) and stores it for
// the handlers. Money-truth inputs come from d.moneyLedger(). Called
// once from main.go; returns the engine for boot-time restore loops.
func (d *deps) wireCreditScore(db *store.DB) *creditscore.Engine {
	eng := creditscore.New(d.moneyLedger())
	if db != nil {
		eng.AttachRepo(store.NewCreditScoreRepo(db))
	}
	if d.audit != nil {
		aud := d.audit
		eng.SetAuditHook(func(ev creditscore.AuditEvent) {
			aud.Append(audit.Record{
				TenantID: ev.TenantID, Actor: ev.Actor, Action: ev.Action,
				EntityType: ev.EntityType, EntityID: ev.EntityID, After: ev.After,
			})
		})
	}
	creditScoreMu.Lock()
	creditScoreEngine = eng
	creditScoreMu.Unlock()
	return eng
}

// creditScore returns the wired engine or fails the request closed.
func (d *deps) creditScore(w http.ResponseWriter) *creditscore.Engine {
	creditScoreMu.RLock()
	eng := creditScoreEngine
	creditScoreMu.RUnlock()
	if eng == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "CREDITSCORE_UNCONFIGURED", errCreditScoreUnconfigured)
		return nil
	}
	if d.ledger != nil {
		eng.SetLedger(d.moneyLedger()) // idempotent wiring (tests build deps directly)
	}
	return eng
}

// creditScoreEnsureRestored rehydrates the tenant's consent register
// once (Restore is idempotent; failures are logged, not fatal — the
// engine stays in-memory and the next request retries). Same pattern as
// ispoEnsureRestored.
func creditScoreEnsureRestored(r *http.Request, eng *creditscore.Engine, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(r.Context(), tenant); err != nil {
		log.Printf("member-svc: creditscore restore %s: %v", tenant, err)
	}
}

// creditScoreMemberGate authorises member self-service on rsaID
// (OwnsRSA) or staff. Unknown linkage fails closed (403).
func creditScoreMemberGate(w http.ResponseWriter, r *http.Request, rsaID string) bool {
	cl := authn.ClaimsOf(r)
	if cl != nil && cl.HasStaffRole() {
		return true
	}
	if cl == nil || !cl.OwnsRSA(rsaID) {
		httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
			errors.New("members may only access their own pension-score"))
		return false
	}
	return true
}

// creditScoreWriteError maps engine errors onto HTTP statuses.
func creditScoreWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, creditscore.ErrConsentRequired):
		httpsrv.WriteError(w, http.StatusForbidden, "CONSENT_REQUIRED", err)
	case errors.Is(err, creditscore.ErrConsentScopeExceeded):
		httpsrv.WriteError(w, http.StatusForbidden, "CONSENT_SCOPE_EXCEEDED", err)
	case errors.Is(err, creditscore.ErrConsentNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, creditscore.ErrNoHistory):
		httpsrv.WriteError(w, http.StatusNotFound, "NO_HISTORY", err)
	case errors.Is(err, creditscore.ErrBadScope), errors.Is(err, creditscore.ErrBadTTL),
		errors.Is(err, creditscore.ErrBadInput):
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "CREDITSCORE_ERROR", err)
	}
}

// creditScoreGrantConsent handles POST /api/v1/credit-score/consents —
// the member grants one partner score access {rsa_id, partner, scope,
// ttl_days} (NDPA: explicit, scoped, time-boxed <= 365 days, revocable).
func (d *deps) creditScoreGrantConsent(w http.ResponseWriter, r *http.Request) {
	eng := d.creditScore(w)
	if eng == nil {
		return
	}
	var in struct {
		RSAID   string `json:"rsa_id"`
		Partner string `json:"partner"`
		Scope   string `json:"scope"`
		TTLDays int    `json:"ttl_days"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	in.RSAID = strings.TrimSpace(in.RSAID)
	if !creditScoreMemberGate(w, r, in.RSAID) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	creditScoreEnsureRestored(r, eng, tenant)
	c, err := eng.Grant(r.Context(), tenant, in.RSAID, in.Partner,
		creditscore.Scope(strings.TrimSpace(in.Scope)), in.TTLDays, time.Now().UTC())
	if err != nil {
		creditScoreWriteError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"consent": c})
}

// creditScoreListConsents handles GET /api/v1/credit-score/consents?rsa_id=
// — the member's own consent register (newest first).
func (d *deps) creditScoreListConsents(w http.ResponseWriter, r *http.Request) {
	eng := d.creditScore(w)
	if eng == nil {
		return
	}
	rsaID := strings.TrimSpace(r.URL.Query().Get("rsa_id"))
	if rsaID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("rsa_id is required"))
		return
	}
	if !creditScoreMemberGate(w, r, rsaID) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	creditScoreEnsureRestored(r, eng, tenant)
	consents := eng.Consents(tenant, rsaID)
	if consents == nil {
		consents = []creditscore.Consent{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"rsa_id": rsaID, "consents": consents})
}

// creditScoreRevokeConsent handles POST /api/v1/credit-score/consents/{id}/revoke
// — NDPA revocable-at-any-time. The caller must own the consent's RSA
// (or be staff).
func (d *deps) creditScoreRevokeConsent(w http.ResponseWriter, r *http.Request) {
	eng := d.creditScore(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	creditScoreEnsureRestored(r, eng, tenant)
	id := r.PathValue("id")
	c, ok := eng.ConsentByID(tenant, id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", creditscore.ErrConsentNotFound)
		return
	}
	if !creditScoreMemberGate(w, r, c.RSAID) {
		return
	}
	revoked, err := eng.Revoke(r.Context(), tenant, id, time.Now().UTC())
	if err != nil {
		creditScoreWriteError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"consent": revoked})
}

// creditScoreMine handles GET /api/v1/credit-score/mine?rsa_id= — the
// member's own score with the full per-factor explanation (NDPA
// transparency).
func (d *deps) creditScoreMine(w http.ResponseWriter, r *http.Request) {
	eng := d.creditScore(w)
	if eng == nil {
		return
	}
	rsaID := strings.TrimSpace(r.URL.Query().Get("rsa_id"))
	if rsaID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("rsa_id is required"))
		return
	}
	if !creditScoreMemberGate(w, r, rsaID) {
		return
	}
	snap, err := eng.Score(r.Context(), httpsrv.TenantOf(r), rsaID, time.Now().UTC())
	if err != nil {
		creditScoreWriteError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"rsa_id":      rsaID,
		"score":       snap.Score,
		"band":        snap.Band,
		"computed_at": snap.ComputedAt,
		"features":    snap.Features,
		"explanation": snap.Explanation,
	})
}

// creditScorePartnerPull handles GET /api/v1/partner/credit-score/{rsaID}?scope=
// — the B2B surface. API-key auth (X-Partner-Id + X-Api-Key) against
// CREDITSCORE_PARTNER_KEYS; consent enforced by the engine. History
// lines are served only under a score_plus_history consent.
func (d *deps) creditScorePartnerPull(w http.ResponseWriter, r *http.Request) {
	eng := d.creditScore(w)
	if eng == nil {
		return
	}
	auth, ok := creditscore.PartnerAuthFromEnv(os.Getenv("CREDITSCORE_PARTNER_KEYS"))
	if !ok {
		// Fail closed: partner keys are provisioned by ops; running the
		// B2B surface without them is a misconfiguration, never a bypass.
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "PARTNER_AUTH_UNSET",
			errors.New("CREDITSCORE_PARTNER_KEYS not configured (partner key issuance is an ops process)"))
		return
	}
	partner := strings.TrimSpace(r.Header.Get("X-Partner-Id"))
	key := r.Header.Get("X-Api-Key") // never logged
	if !auth.Authenticate(partner, key) {
		httpsrv.WriteError(w, http.StatusUnauthorized, "PARTNER_AUTH_INVALID",
			errors.New("invalid partner credentials"))
		return
	}
	rsaID := r.PathValue("rsaID")
	scope := creditscore.Scope(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		scope = creditscore.ScopeScoreOnly
	}
	tenant := httpsrv.TenantOf(r)
	creditScoreEnsureRestored(r, eng, tenant)
	res, err := eng.Pull(r.Context(), tenant, rsaID, partner, scope, time.Now().UTC())
	if err != nil {
		creditScoreWriteError(w, err)
		return
	}
	out := map[string]any{
		"rsa_id":             rsaID,
		"partner":            partner,
		"score":              res.Snapshot.Score,
		"band":               res.Snapshot.Band,
		"scope":              res.Scope,
		"computed_at":        res.Snapshot.ComputedAt,
		"consent_id":         res.Consent.ID,
		"consent_expires_at": res.Consent.ExpiresAt,
	}
	if res.Scope == creditscore.ScopeScorePlusHistory {
		out["history"] = res.History
	}
	httpsrv.WriteJSON(w, http.StatusOK, out)
}

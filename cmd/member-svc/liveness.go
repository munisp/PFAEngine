package main

// Gap 9: challenge-response (active) liveness handlers. These sit alongside
// the Tranche-22 eKYC session handlers: when tenant policy demands high
// assurance (EKYC_REQUIRE_CHALLENGE or a per-session challenge), the client
// performs the issued actions live on camera and posts the per-action
// results back. Fail-closed throughout: no engine -> 503
// LIVENESS_UNCONFIGURED; nonce/expiry/replay errors -> 400; no biometric
// material is accepted, stored or logged on these routes.

import (
	"errors"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/ekyc"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/liveness"
)

var errLivenessUnconfigured = errors.New("liveness challenge engine not configured (set EKYC_REQUIRE_CHALLENGE/LIVENESS_THRESHOLD and SMILE_ID_* for vendor-backed verification)")

// ekycChallengeError maps engine errors onto HTTP responses.
func ekycChallengeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ekyc.ErrSessionNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, ekyc.ErrLivenessNotConfigured):
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED", err)
	case errors.Is(err, liveness.ErrChallengeExpired):
		httpsrv.WriteError(w, http.StatusGone, "CHALLENGE_EXPIRED", err)
	case errors.Is(err, liveness.ErrNonceMismatch), errors.Is(err, liveness.ErrChallengeUsed),
		errors.Is(err, liveness.ErrChallengeNotFound), errors.Is(err, liveness.ErrIncompleteResponse):
		httpsrv.WriteError(w, http.StatusBadRequest, "CHALLENGE_INVALID", err)
	case errors.Is(err, liveness.ErrAttestationRequired):
		httpsrv.WriteError(w, http.StatusForbidden, "ATTESTATION_REQUIRED", err)
	case errors.Is(err, liveness.ErrAttestationFailed):
		httpsrv.WriteError(w, http.StatusForbidden, "ATTESTATION_FAILED", err)
	case errors.Is(err, liveness.ErrAttestationUnconfigured):
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ATTESTATION_UNCONFIGURED", err)
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	}
}

// attestationAuditFields renders the coarse attestation verdict for audit
// records — provider/outcome/reason/key reference only, NEVER raw tokens
// or attestation material. Nil when the seam is off or nothing was
// presented.
func attestationAuditFields(c liveness.Challenge) map[string]any {
	if c.Attestation == nil {
		return nil
	}
	out := map[string]any{
		"attestation_provider": c.Attestation.Provider,
		"attestation_outcome":  c.Attestation.Outcome,
	}
	if c.Attestation.Reason != "" {
		out["attestation_reason"] = c.Attestation.Reason
	}
	if c.Attestation.KeyRef != "" {
		out["attestation_key_ref"] = c.Attestation.KeyRef
	}
	return out
}

// POST /api/v1/ekyc/sessions/{id}/challenge — issue a randomized,
// nonce-bound active-liveness challenge (2-3 actions, 120s TTL).
func (d *deps) ekycIssueChallenge(w http.ResponseWriter, r *http.Request) {
	if d.liveness == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED", errLivenessUnconfigured)
		return
	}
	v, err := d.ekyc.IssueChallenge(httpsrv.TenantOf(r), r.PathValue("id"), actorOf(r))
	if err != nil {
		ekycChallengeError(w, err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: httpsrv.TenantOf(r), Actor: actorOf(r),
			Action: "EKYC_CHALLENGE_ISSUED", EntityType: "ekyc.session", EntityID: v.SessionID,
			After: map[string]any{"challenge_id": v.ID, "actions": len(v.Actions), "expires_at": v.ExpiresAt}})
	}
	httpsrv.WriteJSON(w, 201, v)
}

// ---------------------------------------------------------------------------
// Wave 20 (Track B): action-paired liveness for high-assurance flows.
// A challenge issued here is BOUND to action_type+action_ref; completing it
// with a PASSED verdict mints a single-use pairing ticket that unlocks
// exactly that action (e.g. a micropension withdrawal at/above the pairing
// threshold, or a require_liveness e-sign ceremony). Fail-closed
// throughout: no engine/pairing -> 503; a missing HMAC key
// (LIVENESS_PAIRING_KEY) fails ticket issuance closed -> 503.
// ---------------------------------------------------------------------------

// livenessChallengeView is the wire shape for an action-bound challenge;
// internal state (Used) never leaks.
func livenessChallengeView(c liveness.Challenge) map[string]any {
	return map[string]any{
		"id":           c.ID,
		"session_id":   c.SessionID,
		"actions":      c.Actions,
		"nonce":        c.Nonce,
		"expires_at":   c.ExpiresAt,
		"action_type":  c.ActionType,
		"action_ref":   c.ActionRef,
		"binding_hash": c.BindingHash,
	}
}

// livenessIssueForAction handles POST /api/v1/liveness/challenges — issue
// a randomized, nonce-bound challenge bound to one business action
// (action_type + action_ref). The client performs the actions live and
// completes via /api/v1/liveness/verify to receive the pairing ticket.
func (d *deps) livenessIssueForAction(w http.ResponseWriter, r *http.Request) {
	if d.liveness == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED", errLivenessUnconfigured)
		return
	}
	var in struct {
		SessionID  string `json:"session_id"`
		ActionType string `json:"action_type"`
		ActionRef  string `json:"action_ref"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	in.SessionID = strings.TrimSpace(in.SessionID)
	in.ActionType = strings.TrimSpace(in.ActionType)
	in.ActionRef = strings.TrimSpace(in.ActionRef)
	if in.SessionID == "" || in.ActionType == "" || in.ActionRef == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("session_id, action_type and action_ref are required"))
		return
	}
	c, err := d.liveness.IssueForAction(httpsrv.TenantOf(r), in.SessionID, in.ActionType, in.ActionRef)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: httpsrv.TenantOf(r), Actor: actorOf(r),
			Action: "liveness.challenge_issued", EntityType: "liveness.challenge", EntityID: c.ID,
			After: map[string]any{"session_id": c.SessionID, "action_type": c.ActionType,
				"action_ref": c.ActionRef, "actions": len(c.Actions), "expires_at": c.ExpiresAt}})
	}
	httpsrv.WriteJSON(w, http.StatusCreated, livenessChallengeView(c))
}

// livenessVerifyPairing handles POST /api/v1/liveness/verify — complete an
// action-bound challenge (nonce-bound, single-use, expiry-enforced) and,
// on a PASSED verdict, mint the single-use pairing ticket. When the
// challenge carries no binding the plain verdict is returned without a
// ticket. Ticket issuance with no HMAC key configured fails CLOSED (503)
// — a bound ceremony never silently degrades to an unticketed pass.
func (d *deps) livenessVerifyPairing(w http.ResponseWriter, r *http.Request) {
	if d.liveness == nil || d.livenessPairing == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED", errLivenessUnconfigured)
		return
	}
	var in struct {
		ChallengeID string                  `json:"challenge_id"`
		Nonce       string                  `json:"nonce"`
		Results     []liveness.ActionResult `json:"results"`
		// Wave 30 (Track C): optional device attestation. Required when the
		// engine's ATTEST_MODE=require policy covers this (paired) challenge.
		Attestation *liveness.Attestation `json:"attestation"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.ChallengeID == "" || in.Nonce == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("challenge_id and nonce are required"))
		return
	}
	v, c, err := d.liveness.RespondDetailedAttested(r.Context(), in.ChallengeID, in.Nonce, in.Results, in.Attestation)
	if err != nil {
		if d.audit != nil && c.Attestation != nil {
			after := map[string]any{"challenge_id": in.ChallengeID, "error": "attestation_rejected"}
			for k, val := range attestationAuditFields(c) {
				after[k] = val
			}
			d.audit.Append(audit.Record{TenantID: httpsrv.TenantOf(r), Actor: actorOf(r),
				Action: "liveness.attestation.rejected", EntityType: "liveness.challenge", EntityID: in.ChallengeID,
				After: after})
		}
		ekycChallengeError(w, err)
		return
	}
	resp := map[string]any{"verdict": v}
	if c.BindingHash != "" && v.Passed {
		ticket, expiresAt, err := d.livenessPairing.IssueTicket(c, v)
		if err != nil {
			// Fail-closed: the verdict consumed the challenge; without a
			// ticket the paired action cannot proceed either — the client
			// re-issues the challenge once the key is configured.
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED", err)
			return
		}
		resp["pairing_ticket"] = ticket
		resp["ticket_expires_at"] = expiresAt
		if d.audit != nil {
			after := map[string]any{"challenge_id": c.ID, "action_type": c.ActionType,
				"action_ref": c.ActionRef, "expires_at": expiresAt}
			for k, val := range attestationAuditFields(c) {
				after[k] = val
			}
			d.audit.Append(audit.Record{TenantID: httpsrv.TenantOf(r), Actor: actorOf(r),
				Action: "liveness.pairing.issued", EntityType: c.ActionType, EntityID: c.ActionRef,
				After: after})
		}
	}
	httpsrv.WriteJSON(w, http.StatusOK, resp)
}

// livenessPairingThresholdKobo is the amount (integer kobo) at or above
// which money movement requires a pairing ticket. A non-positive override
// falls back to the ₦1,000,000 default (fail-safe: a misconfigured zero
// can never switch the control OFF for large amounts).
func (d *deps) livenessPairingThresholdKobo() int64 {
	if d.livenessRequiredAboveKobo <= 0 {
		return liveness.DefaultRequiredAboveKobo
	}
	return d.livenessRequiredAboveKobo
}

// livenessPairingConfigured reports whether the pairing engine holds an
// HMAC key (Wave 30 verification-status summary; false means every
// pairing-enforced flow fails closed — reported, never hidden).
func (d *deps) livenessPairingConfigured() bool {
	return d.livenessPairing != nil && d.livenessPairing.Configured()
}

// requireLivenessPairing enforces a valid single-use pairing ticket for
// the action tuple (action_type, action_ref). It audits
// liveness.pairing.verified / liveness.pairing.rejected — never the ticket
// material — and writes the HTTP error on failure. Returns false when the
// request must stop. Fail-closed: no pairing engine or no HMAC key
// configured -> 503; absent/invalid ticket -> 403 LIVENESS_PAIRING_REQUIRED.
func (d *deps) requireLivenessPairing(w http.ResponseWriter, r *http.Request, actionType, actionRef, ticket string) bool {
	tenant, actor := httpsrv.TenantOf(r), actorOf(r)
	reject := func(reason string, err error, keyUnset bool) bool {
		if d.audit != nil {
			d.audit.Append(audit.Record{TenantID: tenant, Actor: actor,
				Action: "liveness.pairing.rejected", EntityType: actionType, EntityID: actionRef,
				After: map[string]any{"action_type": actionType, "action_ref": actionRef, "reason": reason}})
		}
		if keyUnset {
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED", err)
		} else {
			httpsrv.WriteError(w, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED", err)
		}
		return false
	}
	if d.livenessPairing == nil {
		return reject("pairing_unconfigured", errLivenessUnconfigured, true)
	}
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return reject("ticket_absent",
			errors.New("a valid liveness pairing ticket is required for this action"), false)
	}
	if err := d.livenessPairing.VerifyTicket(actionType, actionRef, ticket); err != nil {
		keyUnset := errors.Is(err, liveness.ErrPairingKeyUnset)
		return reject("ticket_invalid", err, keyUnset)
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: tenant, Actor: actor,
			Action: "liveness.pairing.verified", EntityType: actionType, EntityID: actionRef,
			After: map[string]any{"action_type": actionType, "action_ref": actionRef}})
	}
	return true
}

// POST /api/v1/ekyc/sessions/{id}/challenge/respond — submit per-action
// results bound to the challenge nonce. The session gains LivenessPassed on
// success or a challenge_failed risk flag on failure.
func (d *deps) ekycRespondChallenge(w http.ResponseWriter, r *http.Request) {
	if d.liveness == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED", errLivenessUnconfigured)
		return
	}
	var in struct {
		ChallengeID string                  `json:"challenge_id"`
		Nonce       string                  `json:"nonce"`
		Results     []liveness.ActionResult `json:"results"`
		// Wave 30 (Track C): optional device attestation (see
		// docs/LIVENESS-ATTESTATION.md); enforced per ATTEST_MODE policy.
		Attestation *liveness.Attestation `json:"attestation"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.ChallengeID == "" || in.Nonce == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("challenge_id and nonce are required"))
		return
	}
	s, err := d.ekyc.SubmitChallengeResponseAttested(r.Context(), httpsrv.TenantOf(r), r.PathValue("id"),
		in.ChallengeID, in.Nonce, in.Results, in.Attestation, actorOf(r))
	if err != nil {
		ekycChallengeError(w, err)
		return
	}
	if d.audit != nil {
		after := map[string]any{"challenge_id": s.ChallengeID, "passed": s.ChallengePassed, "score": s.ChallengeScore}
		for _, f := range s.RiskFlags {
			if f == "attestation_failed" {
				after["attestation_outcome"] = "failed"
			}
		}
		d.audit.Append(audit.Record{TenantID: httpsrv.TenantOf(r), Actor: actorOf(r),
			Action: "EKYC_CHALLENGE_RESPONDED", EntityType: "ekyc.session", EntityID: s.ID,
			After: after})
	}
	httpsrv.WriteJSON(w, 200, s)
}

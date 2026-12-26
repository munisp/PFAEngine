package main

// Wave 24 pairing rollout (transfer-svc): action-paired liveness for the
// PFA-to-PFA transfer APPROVAL/SETTLEMENT routes — the remaining
// money-mutation gap after benefit (Wave 20) and member-svc (Wave 20/23).
// This reuses the shared internal/liveness engines (challenge + pairing —
// no crypto is duplicated here): the service issues action-bound
// challenges and mints the same single-use HMAC pairing tickets as
// member-svc and benefit-svc (docs/LIVENESS.md), then enforces them at:
//
//   POST /v1/transfers/{id}/submit-cycle  (transfer.approve / {id})
//   POST /v1/transfers/{id}/settle        (transfer.settle  / {id})
//
// gated at/above the kobo threshold (LIVENESS_REQUIRED_ABOVE_KOBO,
// default ₦1,000,000 = 100,000,000 kobo) on the transfer value. The
// challenge/verify routes live UNDER the transfers namespace
// (/v1/transfers/liveness/*) because the top-level /v1/liveness surface
// is owned by member-svc at the gateway.
//
// Fail-closed invariants (identical to benefit-svc/member-svc): engine/
// pairing unconfigured or LIVENESS_PAIRING_KEY unset -> 503; a missing/
// invalid/expired/replayed/wrong-action ticket -> 403
// LIVENESS_PAIRING_REQUIRED. Tickets and audit records never carry
// ticket material or PII.

import (
	"errors"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/liveness"
)

// livenessGate bundles the engines + threshold for the pairing-enforced
// approval/settlement routes. The pairing engine is ALWAYS constructed;
// an unset LIVENESS_PAIRING_KEY fails closed at issue/verify time (503).
type livenessGate struct {
	engine    *liveness.Engine
	pairing   *liveness.Pairing
	aboveKobo int64
}

// livenessGateFromEnv wires the gate from the standard env knobs
// (LIVENESS_THRESHOLD / LIVENESS_PAIRING_KEY / LIVENESS_TICKET_TTL /
// LIVENESS_REQUIRED_ABOVE_KOBO).
func livenessGateFromEnv() *livenessGate {
	return &livenessGate{
		engine:    liveness.New(liveness.ThresholdFromEnv()),
		pairing:   liveness.NewPairing(liveness.PairingKeyFromEnv(), liveness.TicketTTLFromEnv()),
		aboveKobo: liveness.RequiredAboveKoboFromEnv(),
	}
}

// thresholdKobo is the integer-kobo transfer value at or above which
// approval/settlement requires a pairing ticket. A non-positive override
// falls back to the ₦1,000,000 default (fail-safe: a misconfigured zero
// can never switch the control OFF for large amounts).
func (g *livenessGate) thresholdKobo() int64 {
	if g == nil || g.aboveKobo <= 0 {
		return liveness.DefaultRequiredAboveKobo
	}
	return g.aboveKobo
}

// transferActor is the audit actor for the pairing flow: the verified
// caller when the edge injected claims, else the service identity
// (cmd/transfer is edge-authenticated and mounts no RequireAuth itself).
func transferActor(r *http.Request) string {
	if a := authn.ActorOf(r); a != "" {
		return a
	}
	return "transfer-service"
}

// livenessChallengeError maps engine errors onto HTTP responses (mirrors
// the member-svc/benefit-svc contract: 410 CHALLENGE_EXPIRED,
// 400 CHALLENGE_INVALID).
func livenessChallengeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, liveness.ErrChallengeExpired):
		appx.Err(w, http.StatusGone, "CHALLENGE_EXPIRED", err)
	case errors.Is(err, liveness.ErrNonceMismatch), errors.Is(err, liveness.ErrChallengeUsed),
		errors.Is(err, liveness.ErrChallengeNotFound), errors.Is(err, liveness.ErrIncompleteResponse):
		appx.Err(w, http.StatusBadRequest, "CHALLENGE_INVALID", err)
	default:
		appx.Err(w, http.StatusBadRequest, "BAD_REQUEST", err)
	}
}

// transferLivenessIssue handles POST /v1/transfers/liveness/challenges —
// issue a randomized, nonce-bound challenge bound to one business action
// (action_type + action_ref, e.g. "transfer.approve" / the transfer id).
func transferLivenessIssue(g *livenessGate, aud *audit.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if g == nil || g.engine == nil {
			appx.Err(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED",
				errS("liveness challenge engine not configured"))
			return
		}
		var in struct {
			SessionID  string `json:"session_id"`
			ActionType string `json:"action_type"`
			ActionRef  string `json:"action_ref"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, http.StatusBadRequest, "BAD_REQUEST", err)
			return
		}
		in.SessionID = strings.TrimSpace(in.SessionID)
		in.ActionType = strings.TrimSpace(in.ActionType)
		in.ActionRef = strings.TrimSpace(in.ActionRef)
		if in.SessionID == "" || in.ActionType == "" || in.ActionRef == "" {
			appx.Err(w, http.StatusBadRequest, "BAD_REQUEST",
				errS("session_id, action_type and action_ref are required"))
			return
		}
		c, err := g.engine.IssueForAction(appx.TenantOf(r), in.SessionID, in.ActionType, in.ActionRef)
		if err != nil {
			appx.Err(w, http.StatusBadRequest, "BAD_REQUEST", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: transferActor(r),
			Action: "liveness.challenge_issued", EntityType: "liveness.challenge", EntityID: c.ID,
			After: map[string]any{"session_id": c.SessionID, "action_type": c.ActionType,
				"action_ref": c.ActionRef, "actions": len(c.Actions), "expires_at": c.ExpiresAt}})
		appx.JSON(w, http.StatusCreated, map[string]any{
			"id":           c.ID,
			"session_id":   c.SessionID,
			"actions":      c.Actions,
			"nonce":        c.Nonce,
			"expires_at":   c.ExpiresAt,
			"action_type":  c.ActionType,
			"action_ref":   c.ActionRef,
			"binding_hash": c.BindingHash,
		})
	}
}

// transferLivenessVerify handles POST /v1/transfers/liveness/verify —
// complete an action-bound challenge and, on a PASSED verdict, mint the
// single-use pairing ticket. Ticket issuance with no HMAC key configured
// fails CLOSED (503) — a bound ceremony never silently degrades to an
// unticketed pass.
func transferLivenessVerify(g *livenessGate, aud *audit.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if g == nil || g.engine == nil || g.pairing == nil {
			appx.Err(w, http.StatusServiceUnavailable, "LIVENESS_UNCONFIGURED",
				errS("liveness challenge/pairing engine not configured"))
			return
		}
		var in struct {
			ChallengeID string                  `json:"challenge_id"`
			Nonce       string                  `json:"nonce"`
			Results     []liveness.ActionResult `json:"results"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, http.StatusBadRequest, "BAD_REQUEST", err)
			return
		}
		if in.ChallengeID == "" || in.Nonce == "" {
			appx.Err(w, http.StatusBadRequest, "BAD_REQUEST", errS("challenge_id and nonce are required"))
			return
		}
		v, c, err := g.engine.RespondDetailed(in.ChallengeID, in.Nonce, in.Results)
		if err != nil {
			livenessChallengeError(w, err)
			return
		}
		resp := map[string]any{"verdict": v}
		if c.BindingHash != "" && v.Passed {
			ticket, expiresAt, err := g.pairing.IssueTicket(c, v)
			if err != nil {
				// Fail-closed: the verdict consumed the challenge; without a
				// ticket the paired action cannot proceed either — the client
				// re-issues the challenge once the key is configured.
				appx.Err(w, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED", err)
				return
			}
			resp["pairing_ticket"] = ticket
			resp["ticket_expires_at"] = expiresAt
			aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: transferActor(r),
				Action: "liveness.pairing.issued", EntityType: c.ActionType, EntityID: c.ActionRef,
				After: map[string]any{"challenge_id": c.ID, "action_type": c.ActionType,
					"action_ref": c.ActionRef, "expires_at": expiresAt}})
		}
		appx.JSON(w, http.StatusOK, resp)
	}
}

// requireTransferPairing enforces a valid single-use pairing ticket for
// the action tuple (action_type, action_ref). It audits
// liveness.pairing.verified / liveness.pairing.rejected — never the
// ticket material — and writes the HTTP error on failure. Returns false
// when the request must stop. Fail-closed: no pairing engine or no HMAC
// key configured -> 503; absent/invalid ticket -> 403
// LIVENESS_PAIRING_REQUIRED (the same contract benefit-svc serves for
// claim payouts and member-svc for withdrawals/e-sign).
func requireTransferPairing(w http.ResponseWriter, r *http.Request, g *livenessGate, aud *audit.Store, actionType, actionRef, ticket string) bool {
	tenant := appx.TenantOf(r)
	reject := func(reason string, err error, keyUnset bool) bool {
		aud.Append(audit.Record{TenantID: tenant, Actor: transferActor(r),
			Action: "liveness.pairing.rejected", EntityType: actionType, EntityID: actionRef,
			After: map[string]any{"action_type": actionType, "action_ref": actionRef, "reason": reason}})
		if keyUnset {
			appx.Err(w, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED", err)
		} else {
			appx.Err(w, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED", err)
		}
		return false
	}
	if g == nil || g.pairing == nil {
		return reject("pairing_unconfigured", errS("liveness pairing engine not configured"), true)
	}
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return reject("ticket_absent",
			errors.New("a valid liveness pairing ticket is required for this action"), false)
	}
	if err := g.pairing.VerifyTicket(actionType, actionRef, ticket); err != nil {
		return reject("ticket_invalid", err, errors.Is(err, liveness.ErrPairingKeyUnset))
	}
	aud.Append(audit.Record{TenantID: tenant, Actor: transferActor(r),
		Action: "liveness.pairing.verified", EntityType: actionType, EntityID: actionRef,
		After: map[string]any{"action_type": actionType, "action_ref": actionRef}})
	return true
}

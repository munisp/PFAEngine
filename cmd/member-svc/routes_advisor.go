package main

// # --- Wave 33 Track 1: voice-first AI pension advisor ---
// Member-facing conversational advisor (English + Nigerian Pidgin +
// Yoruba + Hausa + Igbo), engine in internal/advisor, NLU/speech sidecar
// in ml/voice_advisor (Python, stdlib-only).
//
// Surface (rows for the central apiRoutes table — the lead adds them):
//
//	POST /api/v1/advisor/chat   {member_id?, text, lang?}
//	     -> {reply_text, intent, lang, slots?, template_key}
//	POST /api/v1/advisor/voice  {member_id?, audio_b64, lang?}
//	     -> {reply_text, reply_audio_b64?, intent, lang, ...}
//
// Auth: member self-service (Wave-6 OwnsRSA) or staff. A member caller's
// RSA is resolved from the verified claims (rsa_ids claim, else the
// subject/actor convention of authn.OwnsRSA); an explicit member_id in
// the body must pass OwnsRSA — unknown linkage fails closed. Staff must
// pass member_id explicitly. Tenant scoping via the X-Tenant-ID context.
//
// Seams (env): ADVISOR_NLU_URL (Python sidecar; unset = built-in Go
// fallback parser for the text path, voice fails CLOSED 503
// VOICE_PROVIDER_UNSET), ADVISOR_TTS_URL (optional text-to-speech for
// voice replies), WHISPER_URL (sidecar-side STT provider).
//
// Privacy: the advisor never logs member text; the engine's Redact
// helper masks PIN/account-number digit runs as defence-in-depth.

import (
	"errors"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/advisor"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
)

// advisorEngine is the process-wide advisor engine, constructed by
// wireAdvisor (called from main after the ledger backend exists).
var advisorEngine *advisor.Engine

// wireAdvisor constructs the advisor engine from the deps: the money-path
// ledger backend (d.moneyLedger — the ledgerswitch backend, reads served
// per the switch contract), the sidecar/TTS URLs from the environment,
// and the member-age lookup the retirement projection needs for the
// platform's programmed-withdrawal simulator (internal/advisory). Stores
// the engine in the package-level advisorEngine.
func (d *deps) wireAdvisor() {
	eng, err := advisor.New(advisor.Config{
		Backend: d.moneyLedger(),
		NLUURL:  httpsrv.Getenv("ADVISOR_NLU_URL", ""),
		TTSURL:  httpsrv.Getenv("ADVISOR_TTS_URL", ""),
		AgeOf: func(tenantID, memberID string) (int, bool) {
			p, ok := d.members.Person(memberID)
			if !ok || p.DOB == "" {
				return 0, false
			}
			age, err := ageFromDOB(p.DOB, time.Now().UTC())
			if err != nil || age <= 0 {
				return 0, false
			}
			return age, true
		},
	})
	if err != nil {
		// moneyLedger() is nil only when deps were built without any
		// ledger (misconfigured boot): fail closed, routes 503.
		advisorEngine = nil
		return
	}
	advisorEngine = eng
}

// advisorEngineOr503 returns the wired engine or fails the request.
func advisorEngineOr503(w http.ResponseWriter) *advisor.Engine {
	if advisorEngine == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ADVISOR_UNCONFIGURED",
			errors.New("advisor engine not configured (call wireAdvisor at boot)"))
		return nil
	}
	return advisorEngine
}

// advisorMember resolves the member scope for an advisor request:
// staff must supply member_id explicitly; a member caller defaults to
// their own RSA (first rsa_ids claim, else the subject) and any explicit
// member_id must pass OwnsRSA (unknown linkage fails closed).
func advisorMember(w http.ResponseWriter, r *http.Request, requested string) (string, bool) {
	cl := authn.ClaimsOf(r)
	if cl == nil {
		httpsrv.WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", errors.New("authentication required"))
		return "", false
	}
	if cl.HasStaffRole() {
		if requested == "" {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_MEMBER",
				errors.New("member_id is required for staff advisor queries"))
			return "", false
		}
		return requested, true
	}
	id := requested
	if id == "" {
		if len(cl.RSAIDs) > 0 {
			id = cl.RSAIDs[0]
		} else {
			id = cl.Subject
		}
	}
	if id == "" || !cl.OwnsRSA(id) {
		httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
			errors.New("members may only use the advisor for their own RSA"))
		return "", false
	}
	return id, true
}

// advisorChat handles POST /api/v1/advisor/chat {member_id?, text, lang?}.
func (d *deps) advisorChat(w http.ResponseWriter, r *http.Request) {
	eng := advisorEngineOr503(w)
	if eng == nil {
		return
	}
	var in struct {
		MemberID string `json:"member_id"`
		Text     string `json:"text"`
		Lang     string `json:"lang"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.Text == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("text is required"))
		return
	}
	memberID, ok := advisorMember(w, r, in.MemberID)
	if !ok {
		return
	}
	reply, err := eng.Chat(r.Context(), httpsrv.TenantOf(r), memberID, in.Text, in.Lang)
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "ADVISOR_REJECTED", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, reply)
}

// advisorVoice handles POST /api/v1/advisor/voice
// {member_id?, audio_b64, lang?}. Voice fails CLOSED with 503
// VOICE_PROVIDER_UNSET when no speech pipeline is configured; the text
// path (/advisor/chat) is unaffected.
func (d *deps) advisorVoice(w http.ResponseWriter, r *http.Request) {
	eng := advisorEngineOr503(w)
	if eng == nil {
		return
	}
	var in struct {
		MemberID string `json:"member_id"`
		AudioB64 string `json:"audio_b64"`
		Lang     string `json:"lang"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.AudioB64 == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("audio_b64 is required"))
		return
	}
	memberID, ok := advisorMember(w, r, in.MemberID)
	if !ok {
		return
	}
	reply, err := eng.Voice(r.Context(), httpsrv.TenantOf(r), memberID, in.AudioB64, in.Lang)
	if err != nil {
		if errors.Is(err, advisor.ErrVoiceProviderUnset) {
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "VOICE_PROVIDER_UNSET", err)
			return
		}
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "ADVISOR_REJECTED", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, reply)
}

// --- end Wave 33 Track 1 ---

// Package advisor implements the Wave 33 Track 1 voice-first AI pension
// advisor engine: multilingual (en/pcm/yo/ha/ig) intent-driven answers
// about a member's REAL pension position — RSA balance, contribution
// history, next contribution due, retirement projection, receipt
// verification guidance and complaint escalation.
//
// Architecture:
//
//	text in ──► NLU (Python sidecar at ADVISOR_NLU_URL, deterministic
//	            rule/keyword engine in ml/voice_advisor; a built-in Go
//	            fallback parser covers English + Pidgin when the sidecar
//	            is not deployed) ──► intent + slots ──► executed against
//	            the ledger backend (ledgerswitch.Backend) ──► rendered
//	            from per-language answer templates.
//
//	voice in ──► sidecar /transcribe (WHISPER_URL provider seam on the
//	             Python side; FAIL-CLOSED 503 VOICE_PROVIDER_UNSET when
//	             unconfigured — the text path is unaffected) ──► text
//	             path ──► optional TTS seam (ADVISOR_TTS_URL).
//
// Privacy: the engine NEVER logs member text, PINs or account numbers
// (see Redact); the reply templates render only balances and dates.
// Scoping: Chat/Voice take the tenant and member id explicitly — the
// caller (cmd/member-svc routes) resolves them from verified auth claims
// (Wave-6 OwnsRSA); the engine trusts its caller's scoping.
package advisor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/advisory"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

// Intent identifiers (kept identical to the Python sidecar's INTENTS).
const (
	IntentBalanceInquiry       = "balance_inquiry"
	IntentContributionHistory  = "contribution_history"
	IntentRetirementProjection = "retirement_projection"
	IntentNextContributionDue  = "next_contribution_due"
	IntentVerifyReceipt        = "verify_receipt_explain"
	IntentComplaint            = "complaint_escalation"
	IntentGeneralInfo          = "general_info"
)

// Languages served by the advisor (ISO-ish codes; pcm = Nigerian Pidgin).
var Languages = []string{"en", "pcm", "yo", "ha", "ig"}

// ErrVoiceProviderUnset is returned by Voice when no speech pipeline is
// configured (ADVISOR_NLU_URL unset, or the sidecar reports WHISPER_URL
// unset). cmd/member-svc maps it to 503 VOICE_PROVIDER_UNSET — the voice
// path fails CLOSED, the text path is unaffected.
var ErrVoiceProviderUnset = errors.New("advisor: voice provider not configured (ADVISOR_NLU_URL / WHISPER_URL)")

// Config wires the engine. Backend is the platform ledger backend
// (ledgerswitch.Backend — the same money-path switch the rest of
// member-svc uses; reads are served from the shadow projection per the
// switch contract). NLUURL is the Python sidecar base URL (env
// ADVISOR_NLU_URL); when empty the built-in Go fallback parser handles
// the text path and Voice fails closed. TTSURL is the optional
// text-to-speech seam (env ADVISOR_TTS_URL). AgeOf optionally resolves a
// member's current age (from the member registry DOB) so the retirement
// projection can use the platform's programmed-withdrawal simulator
// (internal/advisory); when nil or unknown, a documented annuity-certain
// estimate is used instead. Now is the clock (tests inject a fixed one).
// Doer is the HTTP client seam (*http.Client satisfies it; tests inject
// fakes — the engine is hermetic without any live provider).
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

type Config struct {
	Backend    ledgerswitch.Backend
	NLUURL     string
	TTSURL     string
	HTTPClient Doer
	AgeOf      func(tenantID, memberID string) (age int, ok bool)
	Now        func() time.Time
}

// Engine is the advisor. Construct with New; safe for concurrent use.
type Engine struct {
	cfg  Config
	nlu  *nluClient
	tts  *ttsClient
	now  func() time.Time
	age  func(tenantID, memberID string) (int, bool)
	back ledgerswitch.Backend
}

// New builds the engine. Backend must be non-nil.
func New(cfg Config) (*Engine, error) {
	if cfg.Backend == nil {
		return nil, errors.New("advisor: ledger backend is required")
	}
	e := &Engine{cfg: cfg, back: cfg.Backend, now: cfg.Now, age: cfg.AgeOf}
	if e.now == nil {
		e.now = func() time.Time { return time.Now().UTC() }
	}
	hc := httpClient(cfg.HTTPClient)
	e.nlu = newNLUClient(strings.TrimRight(cfg.NLUURL, "/"), hc)
	e.tts = newTTSClient(strings.TrimRight(cfg.TTSURL, "/"), hc)
	return e, nil
}

// NLUConfigured reports whether the sidecar URL is set (the Go fallback
// parser handles the text path when it is not; voice requires it).
func (e *Engine) NLUConfigured() bool { return e.nlu.configured() }

// Reply is one advisor answer.
type Reply struct {
	Intent string `json:"intent"`
	Lang   string `json:"lang"`
	Text   string `json:"reply_text"`
	// AudioB64 is present only when the TTS seam (ADVISOR_TTS_URL) is
	// configured and returned audio for the reply.
	AudioB64 string `json:"reply_audio_b64,omitempty"`
	// Slots echoes the structured facts used in the reply (amounts in
	// kobo) so clients can render rich cards if they want.
	Slots map[string]any `json:"slots,omitempty"`
	// TemplateKey identifies the answer template used (intent.lang) —
	// useful for client-side localisation overrides.
	TemplateKey string `json:"template_key"`
}

// NLUResult is the parsed utterance (sidecar or Go fallback).
type NLUResult struct {
	Intent string
	Lang   string
	Slots  map[string]any
}

// Chat answers a text message. langHint (optional) pins the reply
// language; otherwise the NLU detects it. The member is scoped by the
// caller (tenant + memberID from verified claims).
func (e *Engine) Chat(ctx context.Context, tenantID, memberID, text, langHint string) (*Reply, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("advisor: text is required")
	}
	var nluRes NLUResult
	if e.nlu.configured() {
		res, err := e.nlu.advise(ctx, text, langHint)
		if err == nil {
			nluRes = res
		} else {
			// Sidecar down/unreachable: fall back to the built-in Go
			// parser for the TEXT path (documented behaviour — the
			// advisor degrades, it never hard-fails a chat).
			nluRes = fallbackParse(text, langHint)
		}
	} else {
		nluRes = fallbackParse(text, langHint)
	}
	return e.answer(tenantID, memberID, nluRes)
}

// Voice answers an audio message: transcribe via the sidecar (fail-closed
// when unconfigured), then the text path, then optional TTS.
func (e *Engine) Voice(ctx context.Context, tenantID, memberID, audioB64, langHint string) (*Reply, error) {
	if strings.TrimSpace(audioB64) == "" {
		return nil, errors.New("advisor: audio_b64 is required")
	}
	if !e.nlu.configured() {
		return nil, ErrVoiceProviderUnset
	}
	tr, err := e.nlu.transcribe(ctx, audioB64, langHint)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(tr.Text) == "" {
		return nil, errors.New("advisor: empty transcription")
	}
	lang := tr.Lang
	if langHint != "" {
		lang = langHint
	}
	reply, err := e.Chat(ctx, tenantID, memberID, tr.Text, lang)
	if err != nil {
		return nil, err
	}
	// Optional TTS seam: synthesize the reply text when configured.
	if e.tts.configured() {
		if audio, err := e.tts.speak(ctx, reply.Text, reply.Lang); err == nil {
			reply.AudioB64 = audio
		} // TTS failure never breaks the reply (fail-open, documented)
	}
	return reply, nil
}

// answer executes the intent against real data and renders the template.
func (e *Engine) answer(tenantID, memberID string, nluRes NLUResult) (*Reply, error) {
	intent := nluRes.Intent
	if _, ok := templates[intent]; !ok {
		intent = IntentGeneralInfo
	}
	lang := normalizeLang(nluRes.Lang)
	slots := map[string]any{}
	for k, v := range nluRes.Slots {
		slots[k] = v
	}

	acct := rsaAccountID(memberID)
	vars := map[string]string{}
	switch intent {
	case IntentBalanceInquiry:
		bal := e.back.Balance(acct)
		slots["balance_kobo"] = int64(bal)
		vars["balance"] = FormatNaira(bal)

	case IntentContributionHistory:
		h := e.contributionHistory(tenantID, memberID)
		slots["count"] = h.Count
		slots["total_kobo"] = int64(h.Total)
		vars["count"] = fmt.Sprintf("%d", h.Count)
		vars["total"] = FormatNaira(h.Total)
		if h.Count == 0 {
			vars["last_date"] = "—"
		} else {
			vars["last_date"] = h.LastDate.Format("2006-01-02")
		}

	case IntentRetirementProjection:
		proj := e.projection(tenantID, memberID, nluRes.Slots)
		slots["projection"] = proj.Summary
		vars["years"] = fmt.Sprintf("%d", proj.Years)
		vars["monthly"] = FormatNaira(proj.MonthlyContrib)
		vars["pension"] = FormatNaira(proj.MonthlyPension)
		vars["method"] = proj.Method

	case IntentNextContributionDue:
		h := e.contributionHistory(tenantID, memberID)
		next := nextContributionMonth(h.LastDate, e.now())
		slots["next_due_month"] = next.Format("2006-01")
		vars["next_due"] = next.Format("January 2006")

	case IntentVerifyReceipt, IntentComplaint, IntentGeneralInfo:
		// Pure guidance intents — no account data needed.
	}

	return &Reply{
		Intent:      intent,
		Lang:        lang,
		Text:        render(intent, lang, vars),
		Slots:       slots,
		TemplateKey: intent + "." + lang,
	}, nil
}

// rsaAccountID mirrors cmd/member-svc's rsaAccount convention (the
// member's RSA liability ledger account). Duplicated deliberately:
// internal packages must not import cmd/*.
func rsaAccountID(memberID string) string { return "member-rsa:" + memberID }

// contributionFacts is the member's contribution history summary.
type contributionFacts struct {
	Count    int
	Total    money.Kobo
	LastDate time.Time
}

// contributionHistory scans the ledger journal for contribution postings
// crediting the member's RSA account (memo/reference convention from
// money_path.go: refs carry the "contrib:" prefix). Journal entries are
// already tenant-scoped by the caller filter.
func (e *Engine) contributionHistory(tenantID, memberID string) contributionFacts {
	acct := rsaAccountID(memberID)
	var f contributionFacts
	for _, en := range e.back.Entries() {
		if en.TenantID != tenantID || !strings.HasPrefix(en.Reference, "contrib:") {
			continue
		}
		for _, p := range en.Postings {
			if p.AccountID == acct && p.Credit > 0 {
				f.Count++
				f.Total += p.Credit
				if en.PostedAt.After(f.LastDate) {
					f.LastDate = en.PostedAt
				}
			}
		}
	}
	return f
}

// nextContributionMonth derives the next contribution month: the month
// after the last contribution, or the current month when there is no
// history yet.
func nextContributionMonth(last time.Time, now time.Time) time.Time {
	base := now
	if !last.IsZero() {
		base = last.AddDate(0, 1, 0)
		if base.Before(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)) {
			base = now
		}
	}
	return time.Date(base.Year(), base.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// projectionResult is the retirement-projection answer in kobo.
type projectionResult struct {
	Years          int
	MonthlyContrib money.Kobo
	MonthlyPension money.Kobo
	Method         string // "programmed_withdrawal" | "annuity_certain_estimate"
	Summary        map[string]any
}

// projection computes the retirement projection. When the member's age
// is known (Config.AgeOf) it uses the platform's programmed-withdrawal
// simulator (internal/advisory.SimulateWithdrawal — the G8 engine behind
// GET /api/v1/members/{id}/retirement-projection) with the documented
// default assumptions. Otherwise it falls back to a documented
// annuity-certain estimate (see annuityCertain).
func (e *Engine) projection(tenantID, memberID string, slots map[string]any) projectionResult {
	years := 10
	if y, ok := slotInt(slots, "years"); ok && y >= 1 && y <= 45 {
		years = y
	}
	monthly := e.typicalMonthlyContrib(tenantID, memberID)
	if a, ok := slotFloat(slots, "amount_naira"); ok && a >= 100 {
		monthly = money.NGN(int64(a))
	}
	balance := e.back.Balance(rsaAccountID(memberID))

	if e.age != nil {
		if age, ok := e.age(tenantID, memberID); ok && age > 0 && age < 110 {
			if sim, err := advisory.SimulateWithdrawal(balance, monthly, years, age,
				advisory.DefaultRealReturnBps, advisory.DefaultInflationBps, advisory.LifeExpectancyAge); err == nil {
				return projectionResult{
					Years: years, MonthlyContrib: monthly,
					MonthlyPension: sim.SustainableMonthly,
					Method:         "programmed_withdrawal",
					Summary: map[string]any{
						"method":               "programmed_withdrawal",
						"monthly_pension_kobo": int64(sim.SustainableMonthly),
						"years_to_retire":      years,
						"current_age":          age,
						"balance_kobo":         int64(balance),
						"monthly_contrib_kobo": int64(monthly),
						"assumptions":          sim.Assumptions,
					},
				}
			}
		}
	}
	pot, pension := annuityCertain(balance, monthly, years)
	return projectionResult{
		Years: years, MonthlyContrib: monthly, MonthlyPension: pension,
		Method: "annuity_certain_estimate",
		Summary: map[string]any{
			"method":               "annuity_certain_estimate",
			"monthly_pension_kobo": int64(pension),
			"pot_at_retire_kobo":   int64(pot),
			"years_to_retire":      years,
			"balance_kobo":         int64(balance),
			"monthly_contrib_kobo": int64(monthly),
			"assumptions": map[string]any{
				"annual_growth_bps": annuityGrowthBps,
				"payout_years":      annuityPayoutYears,
				"note":              "age unknown: level-payout annuity-certain estimate, not the programmed-withdrawal simulator",
			},
		},
	}
}

// typicalMonthlyContrib estimates the member's regular monthly
// contribution as the mean of their contribution credits (0 when no
// history) — used as the default ongoing contribution for projections.
func (e *Engine) typicalMonthlyContrib(tenantID, memberID string) money.Kobo {
	h := e.contributionHistory(tenantID, memberID)
	if h.Count == 0 {
		return 0
	}
	return h.Total / money.Kobo(h.Count)
}

// slotInt reads an int slot from NLU output (JSON numbers arrive as
// float64; the Python sidecar may also send ints in direct use).
func slotInt(slots map[string]any, key string) (int, bool) {
	switch v := slots[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	}
	return 0, false
}

// slotFloat reads a float slot.
func slotFloat(slots map[string]any, key string) (float64, bool) {
	switch v := slots[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

package advisor

// nlu.go — NLU plumbing for the advisor engine:
//
//   - nluClient: thin HTTP client for the Python sidecar
//     (ml/voice_advisor) at ADVISOR_NLU_URL — POST /advise for text,
//     POST /transcribe for voice. 3s timeout; no retries (the advisor is
//     interactive — the member can retry faster than a retry storm).
//   - fallbackParse: the built-in Go parser used for the TEXT path when
//     the sidecar is not deployed. English + Nigerian Pidgin keywords
//     only (documented limitation — yo/ha/ig text should run the
//     sidecar). Deterministic, mirrors the Python scoring rule.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// httpClient returns the configured Doer or a sane default.
func httpClient(d Doer) Doer {
	if d != nil {
		return d
	}
	return &http.Client{Timeout: 3 * time.Second}
}

// nluClient talks to the Python sidecar.
type nluClient struct {
	base string // "" when unconfigured
	hc   Doer
}

func newNLUClient(base string, hc Doer) *nluClient { return &nluClient{base: base, hc: hc} }

func (c *nluClient) configured() bool { return c.base != "" }

// advise calls POST {base}/advise {text, lang}.
func (c *nluClient) advise(ctx context.Context, text, lang string) (NLUResult, error) {
	var out struct {
		Intent string         `json:"intent"`
		Slots  map[string]any `json:"slots"`
		Lang   string         `json:"lang"`
	}
	err := c.post(ctx, "/advise", map[string]any{"text": text, "lang": lang}, &out)
	if err != nil {
		return NLUResult{}, err
	}
	return NLUResult{Intent: out.Intent, Lang: out.Lang, Slots: out.Slots}, nil
}

// transcription is the sidecar's /transcribe result.
type transcription struct {
	Text       string
	Lang       string
	Confidence float64
}

// transcribe calls POST {base}/transcribe {audio_b64, hint_lang}. A 503
// VOICE_PROVIDER_UNSET from the sidecar maps onto ErrVoiceProviderUnset
// (fail-closed voice).
func (c *nluClient) transcribe(ctx context.Context, audioB64, hintLang string) (transcription, error) {
	var out struct {
		Text       string   `json:"text"`
		Lang       string   `json:"lang"`
		Confidence *float64 `json:"confidence"`
	}
	err := c.post(ctx, "/transcribe", map[string]any{"audio_b64": audioB64, "hint_lang": hintLang}, &out)
	if err != nil {
		return transcription{}, err
	}
	t := transcription{Text: out.Text, Lang: out.Lang}
	if out.Confidence != nil {
		t.Confidence = *out.Confidence
	}
	return t, nil
}

// post is the shared JSON POST with sidecar error-code mapping.
func (c *nluClient) post(ctx context.Context, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("advisor: nlu sidecar unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		code := ""
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil {
			code = e.Error.Code
		}
		if resp.StatusCode == http.StatusServiceUnavailable && code == "VOICE_PROVIDER_UNSET" {
			return ErrVoiceProviderUnset
		}
		return fmt.Errorf("advisor: nlu sidecar %s: status %d code %s", path, resp.StatusCode, code)
	}
	return json.Unmarshal(data, out)
}

// ttsClient is the optional text-to-speech seam (ADVISOR_TTS_URL):
// POST {base}/speak {text, lang} -> {audio_b64}. Unconfigured = no audio.
type ttsClient struct {
	base string
	hc   Doer
}

func newTTSClient(base string, hc Doer) *ttsClient { return &ttsClient{base: base, hc: hc} }

func (c *ttsClient) configured() bool { return c.base != "" }

func (c *ttsClient) speak(ctx context.Context, text, lang string) (string, error) {
	nlu := &nluClient{base: c.base, hc: c.hc}
	var out struct {
		AudioB64 string `json:"audio_b64"`
	}
	if err := nlu.post(ctx, "/speak", map[string]any{"text": text, "lang": lang}, &out); err != nil {
		return "", err
	}
	if out.AudioB64 == "" {
		return "", errors.New("advisor: tts returned empty audio")
	}
	return out.AudioB64, nil
}

// ---------------------------------------------------------------------------
// Built-in Go fallback parser (text path only; English + Pidgin)
// ---------------------------------------------------------------------------

// fallbackKeywords mirrors a subset of the Python sidecar's lists. The
// fallback is deliberately conservative: it only claims non-general
// intents on clear keyword evidence.
var fallbackKeywords = []struct {
	intent string
	kws    []string
}{
	{IntentBalanceInquiry, []string{
		"balance", "how much", "wetin dey my account", "how much i get", "my money",
	}},
	{IntentContributionHistory, []string{
		"contribution history", "my contributions", "payment history", "statement",
		"wetin i don pay", "contributions",
	}},
	{IntentRetirementProjection, []string{
		"retire", "retirement", "projection", "pension", "wetin i go collect", "wetin i go chop",
	}},
	{IntentNextContributionDue, []string{
		"next contribution", "when is my next", "when do i pay next", "when i go pay next", "contribution due",
	}},
	{IntentVerifyReceipt, []string{
		"receipt", "verify", "verification code", "proof of payment", "confirm payment",
	}},
	{IntentComplaint, []string{
		"complaint", "complain", "wahala", "palava", "i no happy", "not happy", "speak to someone",
	}},
}

// fallbackDetectLanguage detects en vs pcm with a small keyword list
// (fallback limitation: yo/ha/ig require the sidecar).
func fallbackDetectLanguage(text string) string {
	t := " " + strings.ToLower(text) + " "
	for _, kw := range []string{" wetin ", " dey ", " wahala", " palava", "abeg", " i don ", " i no ", " i go ", "make i "} {
		if strings.Contains(t, kw) {
			return "pcm"
		}
	}
	return "en"
}

// fallbackParse classifies text with the Go keyword lists. langHint (if a
// valid code) pins the language, mirroring the sidecar's hint semantics.
func fallbackParse(text, langHint string) NLUResult {
	t := strings.ToLower(text)
	intent := IntentGeneralInfo
	best := 0
	for _, k := range fallbackKeywords {
		score := 0
		for _, kw := range k.kws {
			if strings.Contains(t, kw) {
				score++
			}
		}
		if score > best {
			intent, best = k.intent, score
		}
	}
	lang := langHint
	if !validLang(lang) {
		lang = fallbackDetectLanguage(text)
	}
	return NLUResult{Intent: intent, Lang: lang, Slots: fallbackSlots(text)}
}

// fallbackSlots extracts the same simple slots as the Python sidecar
// (years horizon, YYYY-MM period, explicit-naira amounts).
func fallbackSlots(text string) map[string]any {
	slots := map[string]any{}
	t := strings.ToLower(text)
	fields := strings.FieldsFunc(t, func(r rune) bool {
		return !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'z') && r != '-' && r != ',' && r != '.' && r != '₦'
	})
	for i, f := range fields {
		if f == "years" || f == "year" || f == "yrs" {
			if i > 0 {
				if n, ok := parseSmallInt(fields[i-1]); ok && n >= 1 && n <= 45 {
					slots["years"] = n
				}
			}
		}
		if len(f) == 7 && f[4] == '-' {
			if _, ok := parseSmallInt(f[:4]); ok {
				if m, ok := parseSmallInt(f[5:]); ok && m >= 1 && m <= 12 {
					slots["period"] = f
				}
			}
		}
	}
	if strings.Contains(t, "naira") || strings.Contains(t, "₦") {
		cleaned := strings.NewReplacer("₦", " ", "naira", " ", ",", "").Replace(t)
		for _, f := range strings.Fields(cleaned) {
			if n, ok := parseMoneyish(f); ok && n >= 100 {
				slots["amount_naira"] = n
				break
			}
		}
	}
	return slots
}

func parseSmallInt(s string) (int, bool) {
	n := 0
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
		if n > 100000 {
			return 0, false
		}
	}
	return n, true
}

// parseMoneyish parses "25000" or "25000.00" (no floats: naira*100).
func parseMoneyish(s string) (float64, bool) {
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, false
	}
	whole, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole, frac = s[:i], s[i+1:]
	}
	w, ok := parseSmallInt(whole)
	if !ok {
		return 0, false
	}
	v := float64(w)
	if frac != "" {
		f, ok := parseSmallInt(frac)
		if !ok {
			return 0, false
		}
		for i := 0; i < len(frac); i++ {
			v += float64(f%10) / pow10(len(frac)-i)
			f /= 10
		}
	}
	return v, true
}

func pow10(n int) float64 {
	v := 1.0
	for i := 0; i < n; i++ {
		v *= 10
	}
	return v
}

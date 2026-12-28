# Voice-First AI Pension Advisor (Wave 33 Track 1)

Multilingual conversational pension advisor for members: **English (en),
Nigerian Pidgin (pcm), Yoruba (yo), Hausa (ha), Igbo (ig)** — by text or
voice. Answers questions about the member's REAL position: RSA balance,
contribution history, next contribution due, retirement projection,
receipt verification, and complaint escalation.

## Architecture

```
member-pwa (Advisor.tsx)
   │  POST /api/v1/advisor/chat   {member_id?, text, lang?}
   │  POST /api/v1/advisor/voice  {member_id?, audio_b64, lang?}
   ▼
cmd/member-svc  (routes_advisor.go)
   │  member auth: verified claims, Wave-6 OwnsRSA (unknown linkage fails
   │  closed); staff must pass member_id. Tenant from X-Tenant-ID.
   ▼
internal/advisor (Go engine)
   │  1. NLU: Python sidecar (ADVISOR_NLU_URL) or built-in Go fallback
   │     parser (English + Pidgin only) when the sidecar is absent/down.
   │  2. Intent execution against the ledgerswitch.Backend
   │     (d.moneyLedger()): Balance + journal scan for "contrib:" refs.
   │  3. Retirement projection: platform programmed-withdrawal simulator
   │     (internal/advisory.SimulateWithdrawal — the G8 engine) when the
   │     member's age is known from the registry DOB; otherwise a
   │     documented annuity-certain estimate (internal/advisor/annuity.go,
   │     5% nominal growth, 15-year level payout — conservative).
   │  4. Reply rendering from per-language templates
   │     (internal/advisor/templates.go), amounts as ₦ with thousands
   │     separators.
   ▼
ml/voice_advisor (Python, stdlib-only http.server)
   POST /advise      — deterministic rule/keyword NLU, all 5 languages
   POST /transcribe  — STT provider seam (WHISPER_URL), fail-closed
   GET  /healthz
```

## Intents

| intent | example (en / pcm) | data used |
|---|---|---|
| `balance_inquiry` | "what is my balance?" / "wetin dey my account?" | RSA ledger balance |
| `contribution_history` | "my contribution history" / "wetin I don pay" | journal scan (`contrib:` refs crediting the member RSA) |
| `retirement_projection` | "pension when I retire in 10 years" | balance + simulator/annuity estimate |
| `next_contribution_due` | "when is my next contribution due?" | last contribution month + 1 |
| `verify_receipt_explain` | "how do I verify my receipt?" | guidance (statement verification code) |
| `complaint_escalation` | "I wan complain" | guidance (Support page, 24h SLA) |
| `general_info` | anything else | capability menu |

## Seams (environment variables)

| var | consumer | unset behaviour |
|---|---|---|
| `ADVISOR_NLU_URL` | internal/advisor (Go) | text path uses the built-in Go fallback parser (English + Pidgin keywords); **voice returns 503 VOICE_PROVIDER_UNSET** |
| `WHISPER_URL` | ml/voice_advisor (Python) | `/transcribe` returns **503 VOICE_PROVIDER_UNSET** (fail-closed); `/advise` fully works |
| `ADVISOR_TTS_URL` | internal/advisor (Go) | voice replies carry no `reply_audio_b64` (fail-open: text reply still returned) |

The Go engine expects the sidecar contract: `POST /advise {text, lang}`
→ `{intent, slots, lang, reply_template_key}`; `POST /transcribe
{audio_b64, hint_lang}` → `{text, lang, confidence}`. The TTS seam is
`POST {ADVISOR_TTS_URL}/speak {text, lang}` → `{audio_b64}`.

## Running the sidecar

```sh
cd ml/voice_advisor
python3 server.py            # ADVISOR_PORT (default 8095), WHISPER_URL optional
python3 -m unittest discover # 34 tests
```

Stdlib only — no pip dependencies.

## Privacy & redaction

The engine never logs member text, PINs or account numbers.
`advisor.Redact` masks any digit run of 8+ characters (RSA PIN, NIN,
account number) to `••••<last4>` as defence-in-depth for any diagnostic
path. Replies render only balances and dates; the member scope always
comes from verified auth claims (tenant + RSA id), never from the text.

## Honest caveats (v1)

- **Heuristic NLU v1.** Language detection and intent classification are
  deterministic keyword/character heuristics (documented in
  `ml/voice_advisor/nlu.py`), not a trained model. Short pension-domain
  utterances classify well (unit-tested across all five languages);
  ambiguous or long input falls back to `general_info`.
- **The built-in Go fallback parser covers English + Pidgin only.** For
  Yoruba/Hausa/Igbo text, deploy the Python sidecar (`ADVISOR_NLU_URL`).
- **No live STT/TTS call was made during development.** The Whisper and
  TTS seams were verified against in-process fake providers (HTTP stubs
  in tests); wire a real provider via `WHISPER_URL` / `ADVISOR_TTS_URL`.
- **Translations are human-written v1** (professional register, reviewed
  for meaning, not yet certified). Pidgin follows common Lagos usage.
- **Retirement projection**: with the member's age on file it is the
  platform's programmed-withdrawal simulator with the documented
  defaults (2% real, 15% CPI, horizon 75); without an age it is a
  conservative annuity-certain estimate, and the reply always says the
  figure is an estimate, not a guarantee.
- **Contribution history** reads the ledger journal (refs prefixed
  `contrib:`, credits to the member's RSA account) — the same projection
  the rest of member-svc reads; in dual/TigerBeetle mode reads come from
  the shadow per the ledgerswitch contract.

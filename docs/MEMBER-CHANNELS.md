# Member channels — Wave 9 retirement journeys

This doc maps the Wave-9 member-facing features across the four member
channels: member PWA (`apps/member-pwa`), native app
(`apps/member_flutter`), WhatsApp/chatbot (`internal/chatbot` + `i18n/`) and
the USSD menu (chatbot parity codes). Nigerian-market tailoring throughout:
integer kobo rendered as ₦ only at the edge, English + Nigerian Pidgin
(pcm-NG) copy, low-bandwidth first, no pension jargon.

## Feature matrix

| Feature | PWA | Flutter | WhatsApp/chatbot | USSD |
|---|---|---|---|---|
| 1. Retirement projection ("Wetin my pension go be?") | `Project` view (slider ₦5k–₦500k + presets, years chips, result card, hand-rolled SVG chart, assumptions footnote). Linked from Grow tab, More menu, Dashboard quick actions | `ProjectionScreen` (slider + chips, debounced, widget-built bar chart) under More | Intent `projection` (en+pcm keywords: "wetin my pension go be", "how much i go collect", …) → reply points at the app | `6` |
| 2. One retirement view ("All My Pension Money") | Dashboard card: RSA ₦ + legacy + NSITF + total; USD leg separate | Dashboard `_OneViewCard` (same semantics) | Intent `oneview` ("how much I get for all my pension", "show me all my money") → reply points at Home screen + balance digit | — (covered by `1` balance; menu cap) |
| 3. Transfer tracking | `Transfers` view: reference input (remembers last id), quarter, ETD countdown, milestone timeline | `TransferTrackingScreen` under More | Intent `transfer-status` ("where my transfer dey", "my transfer status") | `5` |
| 4. PPP instant top-up | `TopUp` view: ₦1k/5k/10k/50k chips + custom, rail picker (Paystack card / OPay USSD / NIP), result states, EFCC note ≥ ₦5m | `TopUpScreen` (same flow) | Intent `topup` ("I wan top up my pension", "voluntary contribution") → reply lists the 3 rails + EFCC note | — (needs rendered payment link; stays in-app/WhatsApp; menu cap) |
| 5. FCY USD account card (diaspora) | Dashboard card shown when `retirement-view.fcy != null`: $ balance, retirement/withdrawable split, NRNOA/Domiciliary source type, NFIU note. Never converted to naira | Dashboard `_FcyCard` (same) | — (existing `balance` intent unaffected) | — |
| 6. Nominee staleness nudge (G13) | `Family` banner when `next_reconfirm_due` is in the past: "Your nominee details don pass 1 year…" | `FamilyScreen` banner (same rule) | — (existing `nominee` intent) | `11` |

## API surface used (member-svc contract, Track C)

- `GET /api/v1/members/{id}/retirement-projection?monthly_contrib_kobo=N&years=M`
- `GET /api/v1/members/{id}/retirement-view`
- `GET /api/v1/transfers/{id}/tracking`
- `POST /api/v1/contributions/instant` `{member_id, amount_kobo, rail: paystack|opay|nip}` —
  the response's `nip_instruction` is the structured
  `{bank_name, bank_code, account_number, account_name, amount_kobo, session_id}`
  object (the member's transfer narration carries `session_id` for recon);
  both clients flatten it to a member-facing sentence and tolerate a plain
  string for older deployments. `transfers/{id}/tracking` milestones use
  Go zero-time (`0001-01-01T00:00:00Z`) for pending milestones — both
  clients treat zero-time and empty as "pending".
- `GET /api/v1/members/{id}/fcy/balance` (existing Wave-7 route; account
  view is integer USD cents + `source_type` + `nfiu_threshold_cents`)

## Chatbot/i18n

- New intents: `oneview`, `topup` (enum after `case_status`).
- Extended keywords (longest-keyword-first matching): `projection` gained
  "wetin my pension go be", "how much i go collect", "pension go be";
  `transfer-status` gained "where my transfer dey", "my transfer status".
- New i18n keys in `i18n/en.json` and `i18n/pcm-NG.json`:
  `chat.oneview`, `chat.topup`; refreshed `chat.projection`,
  `chat.transfer_status`, `chat.unknown` copy. Samples:
  - en `chat.oneview`: "All your pension money in one place — RSA (naira),
    dollar (FCY) account, legacy entitlements and NSITF credit — is on your
    Home screen in the app under \"All My Pension Money\"…"
  - pcm `chat.topup`: "You fit add money to your pension sharp sharp for
    the app: 1) pay with card (Paystack), 2) OPay, or 3) NIP bank
    transfer… If na ₦5,000,000 or more, EFCC go hear am as the law talk am."
- USSD: menu stays at 14 items (feature-phone limit). `projection`=6 and
  `transfer-status`=5 already existed; `oneview` is served by the balance
  digit (1) and `topup` intentionally has no digit — documented in
  `USSDCode`'s doc comment.

## Design constraints honoured

- **Low bandwidth (PWA)**: no chart or payment library added — the
  projection chart is hand-rolled inline SVG with a `<table>` fallback;
  all new UI is CSS-only. Bundle delta vs pre-Wave-9: JS 312.25 kB →
  329.93 kB raw (gzip 93.68 kB → 97.98 kB, +4.3 kB), CSS 3.96 kB → 5.71 kB.
- **Money**: integer kobo end-to-end; `formatNaira`/`formatUsd` at the
  edge. FCY balances are shown in dollars and NEVER converted.
- **Language**: all new PWA copy in `src/i18n.ts` en + pcm; chatbot
  replies in both `i18n/*.json` bundles; informal-sector wording
  ("Wetin my pension go be?", "Top up", no jargon).
- **G13 limitation**: the nomination API exposes `next_reconfirm_due` but
  no `updated_at`, so staleness is derived from the due date being in the
  past. If Track C later exposes a timestamp, swap `isStale`/
  `isNominationStale` to compare `updated_at` + 12 months.

## Tests

- PWA: `vitest run` — 22 tests across `src/api.test.ts` (endpoint shapes,
  formatting) and render tests per new view (project, topup, transfers,
  dashboard one-view/FCY, family nudge).
- Flutter: `flutter analyze` clean, `flutter test` — 30 tests (client
  Wave-9 group + `test/wave9_test.dart` widget tests with a mock gateway).
- Chatbot: `go test ./internal/chatbot ./internal/i18n` — en+pcm keyword
  classification matrix extended for the new intents; USSD mapping tests
  assert the menu cap (new intents map to `""`).

## Wave 10 Track C additions

- **Instant top-up settlement can now arrive on a signed webhook**
  (`POST /api/v1/webhooks/instant-rails`, HMAC-SHA256 over the raw body
  with `INSTANT_RAIL_WEBHOOK_SECRET`, event-id idempotent) in addition to
  the existing recon-via-reference/session-id fallback. Member-visible
  effect: a PENDING top-up can flip to **CONFIRMED** (member-RSA credit
  posted) or **FAILED** between app sessions. No client change was needed:
  the PWA `TopUp` view and Flutter `TopUpScreen` render `status` as a
  plain string badge and neither polls, so the new terminal states are
  tolerated as-is. The `TopUp` result copy still tells the member
  settlement lands when the custodian confirms the rail reference —
  that fallback is unchanged.
- **Legacy entitlements are now real data.** The ops ingestion tool
  (`POST /api/v1/ops/legacy-ingest`, staff; CSV / JSONL / JSON envelope,
  all-or-nothing, idempotent per tenant by `source_ref`) populates the
  legacy read model, so the Dashboard "All My Pension Money" card /
  `_OneViewCard` (`GET /api/v1/members/{id}/retirement-view`) shows actual
  AES/CPFA/ABS lines and the NSITF credit instead of an empty `legacy`
  array once migration batches are ingested. Response shape is unchanged —
  no client change.
- **Staff portal** (`apps/staff-portal`) gained a **Legacy ingest** ops
  page for submitting those batches (JSONL/CSV/JSON format picker, shows
  applied/duplicate counts and per-row rejection errors).

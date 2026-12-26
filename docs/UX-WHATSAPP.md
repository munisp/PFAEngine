# WhatsApp member experience (INT-07)

The notification service (`cmd/notification`) turns the T19 keyword
intent engine into a guided, human-centered WhatsApp conversation on the
Meta Cloud API. Design goals: a member — on a smartphone or a feature
phone, in English or Nigerian Pidgin — is never more than one tap (or one
digit) from a useful next step, and never sees a raw error, a balance, or
a full PIN in chat.

## Architecture

```
Meta webhook POST /webhooks/whatsapp
  └─ HMAC verify (vendors.Client.VerifyWebhookSignature)
  └─ ParseInbound + waResolveInteractiveTaps     (button/list taps → canonical text)
  └─ waUX.reply (cmd/notification/whatsapp_ux.go)
       ├─ session touch   (first-run welcome / TTL resume)
       ├─ resolveInput    (number shortcuts → same trigger as taps)
       ├─ dispatch        (menu / support / agent / journey / unknown)
       └─ internal/chatbot stays the deterministic classifier + canned copy
  └─ deliver
       ├─ sendInteractive (Cloud API type=interactive payload)
       └─ fallback: sendText(numbered plain-text rendering)
```

Copy lives in the shipped i18n bundles (`i18n/en.json`,
`i18n/pcm-NG.json`, keys `wa.*`) with built-in English defaults; a missing
bundle or key degrades gracefully, never to a blank message. Parity and
Cloud-API length limits are pinned by tests
(`cmd/notification/locale_test.go`).

## Journey map

Main menu (Cloud API **list message**, numbered — typing the number does
what tapping the row does):

| # | Journey | Row id | Answers with | Next-best-action buttons |
|---|---------|--------|--------------|--------------------------|
| 1 | My RSA balance | `j:balance` | canned `chat.balance` (points to authenticated app/USSD) | See my growth · Top up · Main menu |
| 2 | My contributions | `j:contributions` | canned `chat.last_contribution` | My balance · Set up autopay · Main menu |
| 3 | Claims & benefits | `j:claims` | canned `chat.claims` | Track my case · Talk to an agent · Main menu |
| 4 | RSA transfer | `j:transfers` | canned `chat.transfer_status` | Talk to an agent · Main menu |
| 5 | I-Am-Alive check | `j:alive` | canned `chat.i_am_alive` (links to the PWA pairing flow) | Talk to an agent · Main menu |
| 6 | Family & next-of-kin | `j:family` | canned `chat.nominee` | Talk to an agent · Main menu |
| 7 | Support | `j:support` | `wa.support_body` | Talk to an agent · Track my case · Main menu |

Universal affordances: `0` / `menu` / `back` / any greeting returns the
main menu. Unknown free text answers with the canned help reply **plus**
the guided menu, so a confused member is one tap from a valid path.
Every journey ends with a next-best-action footer nudge (e.g. after
balance → *"Want to see how your fund is growing?"*).

### Example payloads (Cloud API v21, schema-reviewed)

Main menu (list message):

```json
{
  "messaging_product": "whatsapp",
  "recipient_type": "individual",
  "to": "2348030000000",
  "type": "interactive",
  "interactive": {
    "type": "list",
    "body": {"text": "Welcome to PFAEngine! I'm your pension guide here on WhatsApp.\n\nWhat would you like to do? Tap an option below, or reply with its number."},
    "footer": {"text": "Reply 0 or MENU anytime to see this menu again."},
    "action": {
      "button": "View options",
      "sections": [{"rows": [
        {"id": "j:balance", "title": "My RSA balance", "description": "See what is in your RSA today"},
        {"id": "j:support", "title": "Support", "description": "Talk to a real person"}
      ]}]
    }
  }
}
```

Balance journey (reply buttons, next-best action):

```json
{
  "type": "interactive",
  "interactive": {
    "type": "button",
    "body": {"text": "Your RSA balance is on your latest statement. Dial *789# and press 1 to hear it."},
    "footer": {"text": "Want to see how your fund is growing?"},
    "action": {"buttons": [
      {"type": "reply", "reply": {"id": "j:projection", "title": "See my growth"}},
      {"type": "reply", "reply": {"id": "j:topup", "title": "Top up"}},
      {"type": "reply", "reply": {"id": "wa:menu", "title": "Main menu"}}
    ]}
  }
}
```

Pidgin (pcm-NG) footer for the same turn: *"You wan see how your fund dey
grow?"* — warm, plain, no jargon, like a trusted Lagos pension advisor.

### Text fallback (feature phones / interactive unsupported)

```
Your RSA balance is on your latest statement. Dial *789# and press 1 to hear it.

1. See my growth
2. Top up
3. Main menu

Want to see how your fund is growing?
```

Typing `2` is identical to tapping **Top up**; `0` always returns the
menu. If the interactive send fails, the same numbered text is sent
automatically.

## Human escalation

`agent` / `human` / `person` (en + pcm phrasings) opens a casemgmt
**COMPLAINT** case through the member self-service endpoint:

* seam: `POST {MEMBER_SVC_URL}/api/v1/members/{memberID}/cases`
  (tenant `default`, tags `whatsapp`, `chatbot-escalation`) — the
  existing `internal/casemgmt` engine in member-svc;
* member resolution: the shared prefs phone→member mapping
  (`prefs.Store.MemberForPhone`);
* when `MEMBER_SVC_URL` is unset or the sender is unknown, the member
  gets the documented offline copy (`wa.agent_offline`: support phone
  line + in-app Support) — never a technical error;
* the member's message is masked (`maskPII`: digit runs ≥ 4 → last 3
  only) before it is stored in the case, so a pasted PIN/OTP never lands
  in clear text.

## Typed case lookup (Wave 24)

Typing a case reference (`cs-000123` — bare, any casing, or inside a
phrase like *"wetin happen to cs-000123"*) answers with the **live
casemgmt status**, not a canned pointer:

* seam: `GET {MEMBER_SVC_URL}/api/v1/members/{memberID}/cases` — the
  member self-service case list, same endpoint family and transport as
  the escalation POST (tenant header only); the typed reference is
  matched **within the case list of the member mapped to this phone**;
* ownership: scoping the read to that member IS the ownership check —
  another member's case is indistinguishable from a typo, so the
  not-found copy (`wa.case_not_found`) never confirms whether the
  reference exists on someone else's profile;
* the reply renders status, last update and a next step derived from the
  lifecycle state (`wa.case_status_line` + `wa.case_next_*`, en + pcm),
  with Talk-to-an-agent / Main-menu next actions;
* fail-soft: unknown sender, unwired seam or an unreachable member-svc
  all fall back to the canned `chat.case_status` reply (which points at
  the app) — never a technical error.

## Safety rules (pinned by tests)

* **No balances in chat.** The balance journey points to the
  authenticated channels (app / `*789#`); no amount is ever sent on
  WhatsApp (matches the existing auth gate).
* **No full PINs.** `notify.MaskPIN` shows only the last 3 characters;
  `maskPII` is applied to everything member-supplied that is echoed or
  escalated.
* **No liveness bypass.** The Alive journey only links out to the
  existing PWA pairing flow (`Home → I-Am-Alive` →
  `POST /api/v1/liveness/challenges` + `/api/v1/liveness/verify` in
  member-svc); it is never reimplemented in chat.
* **Error copy** never exposes technical detail (`wa.agent_offline`,
  `error_generic`).
* **Proactive flows stay opt-in** — this layer only answers inbound
  messages; outbound templates keep their existing consent wiring.

## Sessions

Per-sender in-memory sessions (same model as `prefs.Store`) carry only
`greeted`, `lastAt` and the pending numbered options — no PII. TTL is 30
minutes; expiry produces a polite *"Welcome back!"* resume, a first-ever
contact gets the welcome + guided menu.

## Known gaps / follow-ups

* **No live Meta API in CI/dev.** Payload correctness is schema-reviewed
  against Cloud API v21 and enforced by `Validate()` + payload-shape
  tests; the live send path (`waInteractiveSender`) is wired but queued
  behind real credentials.
* **Sessions and the phone→member map are per-process.** Horizontal
  scaling needs a shared store (Postgres/Redis), same caveat as
  `deps.resolveLocale`.
* **Case lookup shares the per-process phone→member map.** The typed
  case lookup (Wave 24) is wired to live casemgmt reads, but cross-service
  member resolution still needs a shared store (above); without it the
  canned reply points to Support in the app.
* Meta CTA-URL buttons (deep link straight into the PWA Alive screen)
  are a natural next step once a public PWA URL is canonical.

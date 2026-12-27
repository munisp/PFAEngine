# Gap 9 — Challenge-Response (Active) Liveness / Anti-Spoofing

Status: implemented (`internal/liveness`, wired into `internal/ekyc` and
`cmd/member-svc`). Vendor endpoint spec is **assumed** — see caveats.

## Threat model

Passive liveness (MiniFASNet frame scoring in the kyc-service sidecar)
analyzes selfie frames the client uploads. It is necessary but not
sufficient for PenCom-grade high-assurance flows (account opening, benefit
withdrawal) because an attacker can feed the capture pipeline:

1. **Replay attacks** — a recorded video of the victim played back to the
   camera (or injected past it). Texture-based passive PAD models lose to
   high-quality replays on modern screens.
2. **Printed-photo / mask attacks** — a still photograph or 2D mask
   presented to the camera; cheap and effective against single-frame
   passive checks.
3. **Deepfake / injection attacks** — synthetic video pushed through a
   virtual camera or a compromised/tampered client, bypassing the physical
   camera entirely. Passive analysis runs on attacker-controlled pixels.

**Challenge-response (active liveness)** binds the session to a live human
*right now*: the server issues a randomized, nonce-bound, short-lived
sequence of actions (`BLINK`, `TURN_LEFT`, `TURN_RIGHT`, `SMILE`, `NOD`)
that the user must perform. A replayed video cannot anticipate the random
action sequence, and the nonce + single-use + TTL semantics make
replay-of-response worthless.

## Passive vs active

| | Passive (existing) | Active (Gap 9) |
|---|---|---|
| Signal | MiniFASNet texture/moiré scoring of frames | Randomized action sequence bound to nonce |
| Defeats | printed photo (low quality), static screen | replay video, printed photo, scripted injection |
| UX | frictionless | 5-15s guided action sequence |
| Endpoint | `POST /v1/ekyc/sessions/{id}/biometric` | `POST .../challenge` + `POST .../challenge/respond` |
| Required when | default | `EKYC_REQUIRE_CHALLENGE=true` or a challenge was issued |

The two compose: passive scoring still runs when the sidecar is available;
active liveness adds the anti-replay guarantee. **Fail-closed invariants:**

- When `EKYC_REQUIRE_CHALLENGE=true`, `SubmitBiometric` rejects with
  `ErrChallengeRequired` — the passive path is closed.
- Once a challenge is issued for a session, the passive path is closed for
  that session (state guard).
- `Decide` never auto-approves a session whose required challenge is
  unpassed (`challenge_incomplete` flag → manual review).
- A failed challenge flags `challenge_failed` (weight 60 → REJECT).
- Handlers return `503 LIVENESS_UNCONFIGURED` when no engine is wired.

## Protocol

```
client                                member-svc
  |-- POST /v1/ekyc/sessions/{id}/challenge ------------->|
  |<- 201 {id, session_id, actions, nonce, expires_at} ---|
  |   (user performs actions on camera; client-side       |
  |    action detection or vendor SDK produces results)   |
  |-- POST .../challenge/respond ------------------------>|
  |    {challenge_id, nonce, results:[{action,passed,score}]}
  |<- 200 Session (challenge_passed, challenge_score) ----|
```

Verdict rule (in `internal/liveness`): **every** challenged action must be
reported and passed, AND the mean action score must be ≥ threshold
(default `0.60`, env `LIVENESS_THRESHOLD`). The challenge is consumed on
any response — there is no partial-probe retry against the same nonce.

Challenge properties: 2-3 distinct actions sampled with `crypto/rand`;
nonce = 16 bytes `crypto/rand` hex; TTL 120s; one active challenge per
session (re-issue invalidates the prior one); nonces compared in constant
time; single-use.

## Action pairing (Wave 20) — binding the proof to the business action

### Threat model: replay ACROSS actions

A passed challenge proves "a live human completed challenge C". Without
pairing it says nothing about **which** action that proof was meant to
unlock: an attacker who captures (or coerces) one legitimate liveness
ceremony could present the pass against a *different* high-assurance
action — a withdrawal over the threshold, a nominee change, a benefit
claim initiation, an e-sign ceremony. Pairing closes the gap by making the
proof non-fungible:

1. **Issue for the action** — `POST /v1/liveness/challenges` with
   `{session_id, action_type, action_ref}` (e.g. `"withdrawal"` /
   `"micropension:rsa-123"`, or `"esign"` / the esign session id). The
   challenge record carries the binding hash
   `H = sha256(tenant|session|action_type|action_ref|nonce|expiry)`.
2. **Complete for a ticket** — `POST /v1/liveness/verify` with the usual
   `{challenge_id, nonce, results}`. On a PASSED verdict over a bound
   challenge the service mints a **pairing ticket**: `plt1.<id>.<expiryUnix>.<hmac>`
   where the HMAC-SHA256 (key `LIVENESS_PAIRING_KEY`) covers
   `plt1|id|binding_hash|expiry`. The ticket authenticates the binding, not
   the bearer — it can only ever unlock the action tuple it was minted for.
3. **Enforce at the action** — the high-assurance route calls
   `Pairing.VerifyTicket(action_type, action_ref, ticket)`:
   well-formed → issued-here → HMAC intact → not expired → not used →
   bound to the SAME action tuple. Any failure is `403
   LIVENESS_PAIRING_REQUIRED` (or `503 LIVENESS_PAIRING_UNCONFIGURED` when
   the HMAC key is unset — fail-closed, never a pass).

### Lifecycle / semantics

- **Single-use**: a *successful* verify consumes the ticket; replay
  returns "ticket already used". Failed verifies (wrong action, tampered
  MAC) do NOT consume it — a probe cannot burn a legitimate ticket.
- **TTL**: tickets live `LIVENESS_TICKET_TTL` seconds (default 120) from
  minting; expiry is HMAC-covered and fail-closed.
- **One active challenge per session**: re-issue invalidates the prior
  challenge (same rule as the eKYC flow).
- **In-memory only**: tickets and challenges hold no PII; a restart
  invalidates in-flight tickets (clients re-run liveness).
- **Audit**: `liveness.pairing.issued`, `liveness.pairing.verified` and
  `liveness.pairing.rejected` are appended to the WORM chain with the
  action tuple and a coarse reason — **never the ticket material**.

### Enforcement points (coverage)

| Flow | Rule |
|---|---|
| `POST /v1/members/{id}/micropension/withdrawals` | amount_kobo ≥ `LIVENESS_REQUIRED_ABOVE_KOBO` (default ₦1,000,000 = 100,000,000 kobo) requires a ticket bound to `withdrawal` / `micropension:{memberID}` (pass it as `liveness_ticket`). ₦1 below the threshold is free; the threshold itself requires pairing. |
| `POST /v1/esign/sessions` + `.../sign` | sessions created with `"require_liveness": true` always require a ticket bound to `esign` / `{session_id}` at signing time (in addition to the OTP). The flag persists (`db/migrations/0040_esign_require_liveness.sql`) so a restart can never silently downgrade the requirement. |
| `POST /v1/succession/nominations` (member-svc) | **always paired, regardless of amount**: a nomination silently redirects every future death-benefit payout — an identity-level change with no meaningful kobo threshold. Create, update (a nomination replaces the current one in full) and delete ride this route; the ticket is bound to `nominee.update` / `{member_id}`. Reads (`GET .../nominations`, `GET .../due`) are NOT paired. |
| `POST /v1/claims/{id}/instruct-payment` (benefit-svc) | claim amount ≥ `LIVENESS_REQUIRED_ABOVE_KOBO` (default ₦1m) requires a ticket bound to `claim.instruct_payment` / `{claim_id}` (MoveMoney: debits the member RSA against PAYOUT-CLEARING). Below the threshold is free. |
| `POST /v1/claims/{id}/confirm-paid` (benefit-svc) | same kobo threshold, ticket bound to `claim.confirm_paid` / `{claim_id}` (MoveMoney: settles PAYOUT-CLEARING → PAYOUT-SETTLED). |
| `POST /v1/transfers/{id}/submit-cycle` (transfer-svc) | transfer value ≥ `LIVENESS_REQUIRED_ABOVE_KOBO` (default ₦1m) requires a ticket bound to `transfer.approve` / `{transfer_id}` — the staff APPROVAL step that submits the transfer into the RTS quarterly cycle. Below the threshold is free; unknown transfers fall through to the service's own error (no gate-side leak). |
| `POST /v1/transfers/{id}/settle` (transfer-svc) | same kobo threshold on the transfer value, ticket bound to `transfer.settle` / `{transfer_id}` (settlement moves the value between PFAs and restarts the 365-day clock). |

Benefit-svc pairing notes (Wave 20 rollout): pairing tickets are
verified by the process that issued them (the engine is in-memory), so
**benefit-svc mints its own tickets** with the same shared
`internal/liveness` engine and the same `LIVENESS_PAIRING_KEY` — no
duplicated crypto. Its challenge/verify routes live under the claims
namespace because the gateway owns top-level `/api/v1/liveness` on
member-svc:

- `POST /v1/claims/liveness/challenges` `{session_id, action_type,
  action_ref}` → bound challenge (staff-gated, like the payout routes).
- `POST /v1/claims/liveness/verify` `{challenge_id, nonce, results}` →
  verdict + `pairing_ticket` on PASS (fail-closed 503 when the HMAC key
  is unset).

Transfer-svc pairing notes (Wave 24 rollout — the remaining
money-mutation gap): like benefit-svc, **transfer-svc mints and verifies
its own tickets** with the shared `internal/liveness` engine and the
same `LIVENESS_PAIRING_KEY` (the pairing engine is in-memory, so tickets
are verified by the process that issued them). The gate reads the
transfer value from the service's own record — the ticket is bound to
`transfer.approve` (submit-cycle = staff approval into the RTS cycle)
and `transfer.settle` (settlement between PFAs), never to a
client-supplied amount. Its challenge/verify routes live under the
transfers namespace because the gateway owns top-level
`/api/v1/liveness` on member-svc:

- `POST /v1/transfers/liveness/challenges` `{session_id, action_type,
  action_ref}` → bound challenge.
- `POST /v1/transfers/liveness/verify` `{challenge_id, nonce, results}` →
  verdict + `pairing_ticket` on PASS (fail-closed 503 when the HMAC key
  is unset).

Both gated mutations accept the ticket as an optional JSON body field
`liveness_ticket` (the routes historically take no body; an absent body
simply means "no ticket presented"). Transfer initiation
(`POST /v1/transfers`) is deliberately NOT paired: it moves no money —
the pairing gates sit on the approval and settlement mutations, matching
the benefit instruct-payment/confirm-paid split.

The enforcement contract is identical everywhere: missing/invalid/
expired/replayed/wrong-action ticket → `403 LIVENESS_PAIRING_REQUIRED`;
`LIVENESS_PAIRING_KEY` unset → `503 LIVENESS_PAIRING_UNCONFIGURED`.
Audit events `liveness.pairing.issued` / `.verified` / `.rejected` are
appended with the action tuple and a coarse reason — never the ticket
material. The death-claim payout path (`payoutDeathClaim`, internal
service call after the PenCom dual-control stage) is deliberately not
ticket-gated: it is not a client-reachable mutation.

### Env knobs (pairing)

| Env var | Default | Meaning |
|---|---|---|
| `LIVENESS_PAIRING_KEY` | unset (**fail-closed**) | HMAC-SHA256 key for pairing tickets. When unset, ticket issue/verify is an error and every enforced call-site answers 503. |
| `LIVENESS_TICKET_TTL` | `120` (seconds) | pairing-ticket lifetime |
| `LIVENESS_REQUIRED_ABOVE_KOBO` | `100000000` (₦1m) | integer-kobo amount at or above which money movement requires a pairing ticket; non-positive values fall back to the default (a misconfigured zero can never switch the control off) |

### UI contract (member-pwa / staff UI — backend delivered this wave)

For a paired flow the client MUST:

1. Derive the action tuple from the business action
   (`action_type`, `action_ref` — e.g. `"withdrawal"` /
   `"micropension:{memberID}"`, or `"esign"` / the signing-session id).
2. `POST /v1/liveness/challenges` `{session_id, action_type, action_ref}`
   → render `actions` with the same guidance/countdown as the eKYC flow
   (`expires_at`, 120s).
3. `POST /v1/liveness/verify` `{challenge_id, nonce, results}` → on
   `verdict.passed` the response carries `pairing_ticket` +
   `ticket_expires_at`.
4. Submit the business action **with** `liveness_ticket` before
   `ticket_expires_at`. On `403 LIVENESS_PAIRING_REQUIRED` re-run the
   ceremony (tickets are single-use); on `503
   LIVENESS_PAIRING_UNCONFIGURED` surface "liveness temporarily
   unavailable" (ops must set `LIVENESS_PAIRING_KEY`) — never retry in a
   loop.

## Client UX contract (Flutter / PWA)

- **Issue** the challenge when the session reaches the biometric step
  (state `BIOMETRIC`, or call directly from `IDENTITY_CHECK` — issuing
  transitions the session to `BIOMETRIC`).
- **Render** `actions` in order. Suggested per-action guidance:
  `BLINK` ("blink slowly"), `TURN_LEFT`/`TURN_RIGHT` ("turn your head"),
  `SMILE` ("smile"), `NOD` ("nod once").
- **Timing**: the whole sequence must complete within 120 seconds
  (`expires_at`). Show a countdown; on expiry request a fresh challenge
  (`410 CHALLENGE_EXPIRED`).
- **Action detection** is the client's responsibility (e.g. on-device ML
  Kit / vendor SDK). Report one `{action, passed, score∈[0,1]}` per
  challenged action, in any order.
- **Retry policy**: a failed or incomplete response consumes the
  challenge — issue a new one and retry the full sequence. Do not retry
  the same `challenge_id`/`nonce` (`400 CHALLENGE_INVALID`). After a
  failure the session carries the `challenge_failed` risk flag, which
  forces REJECT at decision time; staff override via the KYC_REVIEW case
  remains the recovery path.
- **Never** upload raw frames to these endpoints; they accept no imagery.

## Privacy / persistence

No selfie frames or base64 imagery are stored, persisted or logged anywhere
in this flow. Session snapshots (`ekyc.session`) carry only verdict
metadata: `challenge_required`, `challenge_passed`, `challenge_score`,
`challenge_id`. The vendor path (`RespondWithProvider`) streams the selfie
to the vendor over TLS and discards it.

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `EKYC_REQUIRE_CHALLENGE` | unset (off) | `true` mandates active liveness for all sessions (high-assurance tenants) |
| `LIVENESS_THRESHOLD` | `0.60` | minimum mean action score for a PASSED verdict |
| `SMILE_ID_PARTNER_ID` + `SMILE_ID_API_KEY` | unset | both required to enable the Smile ID SmartSelfie provider |
| `SMILE_ID_BASE_URL` | `https://api.smileidentity.com` | override for sandbox |

## Smile ID pairing

`liveness.FromEnv()` returns a `SmileIDProvider` when both Smile ID
credentials are set, else `nil` (local/mock scoring mode — the challenge
engine works standalone with client-reported action results). The provider
signs requests exactly like the existing `internal/vendors` Smile ID
adapter (HMAC-SHA256 over `timestamp+partner_id+"sid_request"`, base64 of
hex) and POSTs:

```
POST {SMILE_ID_BASE_URL}/v2/smart-selfie
{partner_id, timestamp, signature, session_id, job_type: "smart_selfie_active",
 actions: [...], image_b64: <selfie>}
→ {ResultCode, ResultText, ConfidenceValue (0-100), LivenessPassed}
```

The adapter is fail-closed: vendor 5xx, transport errors, or malformed
responses are errors (never a pass); non-success result codes yield
`passed=false`.

## Honest caveats

- **ASSUMED-SPEC**: the `/v2/smart-selfie` endpoint path and the
  request/response field names above are extrapolated from the existing
  Smile ID v2 adapter conventions, NOT from official SmartSelfie docs.
  Reconcile with Smile Identity's documentation before production use;
  only the signature scheme is known-good (mirrors `internal/vendors`).
- **Client-side capture integrity is mitigated, not solved.** Action
  detection happens on the client (or vendor SDK); a fully compromised
  client can lie about `passed`/`score`. Server-side we mitigate with
  randomization, nonce binding, single-use and TTL. **Wave 30 (Track C)
  adds the device-attestation seam** — Google Play Integrity and Apple
  App Attest verification with `off`/`report`/`require` policy modes on
  the challenge verify path; see
  [docs/LIVENESS-ATTESTATION.md](LIVENESS-ATTESTATION.md). It is
  **off by default**, and rooted/emulator detection remains probabilistic
  rather than absolute — vendor-side active verification (Smile ID
  SmartSelfie enrollment) plus attestation together are the
  production-grade answer.
- A failed challenge flags `challenge_failed` (weight 60) and that flag is
  sticky within the session — a later pass does not clear it (consistent
  with the existing risk-flag model). Recovery is ops override on the
  KYC_REVIEW case.
- Challenges are in-memory only; a process restart invalidates in-flight
  challenges (clients re-issue). This is deliberate: challenge state
  contains no PII and re-issue is cheap.

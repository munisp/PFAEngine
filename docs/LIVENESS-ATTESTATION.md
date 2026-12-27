# Device Attestation for Liveness (Wave 30, Track C)

Status: implemented (`internal/liveness/attest*.go`), wired into the
challenge verify path (`internal/liveness`, `internal/ekyc`,
`cmd/member-svc`). **Default is OFF — zero behaviour change unless
`ATTEST_MODE` is set.**

This document closes the "client-side capture integrity" gap called out in
[docs/LIVENESS.md](LIVENESS.md) honest caveats: the liveness engine
randomizes actions and binds them to a nonce, but a fully compromised
client can simply *lie* about `passed`/`score`. Device attestation makes
the client prove — cryptographically, hardware-backed — that the response
came from a genuine, untampered app build on real device hardware.

## Architecture

```
client (Play Integrity / App Attest SDK)        member-svc
  |-- POST /v1/liveness/challenges ------------>|
  |<- {id, actions, nonce, expires_at} ---------|
  |   (actions performed; attestation fetched    |
  |    from Google/Apple BOUND to the nonce)     |
  |-- POST /v1/liveness/verify ----------------->|
  |    {challenge_id, nonce, results,            |
  |     attestation: {provider, ...}}            |
  |<- 200 verdict (+ pairing_ticket) / 403 / 503 |
```

The seam lives in `internal/liveness`:

| File | Role |
|---|---|
| `attest.go` | Policy engine (`ATTEST_MODE`), `Attestation`/`AttestVerdict` types, engine wiring (`RespondDetailedAttested`), config from env. |
| `attest_play.go` | Google Play Integrity verdict-JWT verification + the JWKS cache (TTL cache, kid-rotation refresh, single-flight, negative cache — same discipline as `internal/keycloak`, whose client is package-private). |
| `attest_apple.go` | Apple App Attest: cert-chain validation against the pinned Apple root, counter monotonicity (snapshot-persisted), assertion verification. |
| `attest_cbor.go` | Stdlib-only definite-length CBOR subset (decode + encode). **No new external dependencies.** |

Only **coarse** verdict data (`provider`, `outcome`, `reason`, truncated
`key_ref`) is ever recorded on the challenge record, the eKYC risk flags
and the audit chain. Raw verdict JWTs, attestation objects, certificates
and assertion bytes are verified in memory and discarded — never stored,
persisted or logged.

## Policy modes (`ATTEST_MODE`)

| Mode | Behaviour |
|---|---|
| `off` (default) | Seam inert. The `attestation` request field is ignored; pre-existing behaviour is byte-compatible. |
| `report` | Presented attestations are verified and the coarse verdict is recorded on the challenge/audit. A **failed** attestation adds the `attestation_failed` risk flag (weight 40 → MANUAL_REVIEW) on the enclosing eKYC session. Never blocks the flow. |
| `require` | Fail-closed on the challenge verify path for **action-paired** challenges (the at/above-pairing-threshold high-assurance class): missing attestation → `403 ATTESTATION_REQUIRED`; failed verification → `403 ATTESTATION_FAILED`; provider keys/endpoints unset → `503 ATTESTATION_UNCONFIGURED`. Unpaired challenges keep report semantics unless `ATTEST_REQUIRE_ALL=true`. |

A failed attestation check **consumes the challenge** (same as an
incomplete response): there is no partial-probe retry against the same
nonce; the client re-issues the challenge.

## Provider 1: Google Play Integrity

The client requests an integrity token from the Play Integrity API with
`nonce = base64(liveness challenge nonce)` and posts the returned verdict
JWT as `attestation: {provider: "play_integrity", token: "<jwt>"}`.

Server-side verification (`attest_play.go`):

1. Header `alg` must be `RS256`; `kid` is resolved against Google's public
   JWKS (`https://www.googleapis.com/oauth2/v3/certs`, overridable for
   tests via `PLAY_INTEGRITY_JWKS_URL`) through a caching fetcher:
   1-hour TTL cache, refresh on unknown kid (rotation), single-flight
   in-flight dedupe, 30s negative cache on fetch failure. Fetch failures
   fail closed.
2. RS256 signature over `header.payload`.
3. `exp` / `iat` within `ATTEST_STRICT_CLOCK_SKEW` (default 60s).
4. `aud` (string or array) must contain `PLAY_INTEGRITY_PACKAGE`; when
   `requestDetails.requestPackageName` is present it must match too.
5. `requestDetails.nonce` base64-decodes to exactly the challenge nonce
   (constant-time compare) — binds the verdict to THIS ceremony.
6. `appIntegrity.appRecognitionVerdict == "PLAY_RECOGNIZED"` and
   `deviceIntegrity.deviceRecognitionVerdict` contains
   `MEETS_DEVICE_INTEGRITY`.
7. `accountDetails.appLicensingVerdict` is checked only when
   `PLAY_INTEGRITY_REQUIRE_LICENSED=true` (optional per policy).

### Play Console setup (ops)

1. Link the app to a Google Cloud project in Play Console → Setup → App
   integrity, and enable the Play Integrity API in that Cloud project.
2. The client integrates the Play Integrity library and requests tokens
   with the server-issued nonce.
3. Set `PLAY_INTEGRITY_PACKAGE` to the Android application id
   (e.g. `ng.pfa.member`).
4. Choose `ATTEST_MODE=report` first, watch `attestation_failed` rates,
   then switch to `require`.

## Provider 2: Apple App Attest

Two-step flow. Enrollment (once per install/key):

```
attestation: {
  provider: "app_attest",
  key_id:   "<hex or base64 SHA-256 of the credential public key>",
  object:   "<base64 CBOR attestation object>"
}
```

Ongoing proof (per challenge):

```
attestation: {
  provider:    "app_attest",
  key_id:      "<same key id>",
  assertion:   "<base64 CBOR assertion {authenticatorData, signature}>",
  client_data: "<base64 of the liveness challenge nonce>"
}
```

Server-side verification (`attest_apple.go`):

- **Attestation**: `fmt == "apple-appattest"`; the `attStmt.x5c` chain
  (credential cert → intermediates) validates against the **pinned Apple
  App Attestation Root CA** (PEM embedded in `attest_apple.go`, sourced
  from <https://www.apple.com/certificateauthority/Apple_App_Attestation_Root_CA.pem>;
  `APP_ATTEST_ROOT_CA_PEM` overrides it for tests ONLY). The credential
  key must be ECDSA P-256; its SHA-256 over the uncompressed SEC 1 point
  must equal the presented `key_id`. `authenticatorData`'s `rpIdHash` must
  equal `SHA256(APP_ATTEST_APP_ID)` where the app id is
  `"<teamID>.<bundleID>"`, the user-presence flag must be set, and the
  receipt must be present (see honest limits).
- **Assertion**: the registered credential key (from attestation)
  verifies the ECDSA-P256 signature over
  `authenticatorData || SHA256(clientData)`; `clientData` must BE the
  liveness nonce, binding the signature to this ceremony. `rpIdHash`,
  user-presence and counter checks apply as in attestation.
- **Counter monotonicity** per `keyId` defeats replay: the signature
  counter must strictly increase across attestation and every assertion.
  The high-water mark (plus the registered public key point — no PII)
  persists via the snapshot framework (kind `liveness.attest_counter`,
  `_global` scope), so a process restart cannot silently rewind the replay
  window. Restore is monotonic-max.

### Apple setup (ops)

1. Enable the **App Attest** capability (App ID + entitlement) in the
   Apple Developer portal and Xcode project.
2. The client uses `DCAppAttestService`: `generateKey`, `attestKey`
   (attestation object to the server), then `generateAssertion` per
   challenge with `clientDataHash = SHA256(nonce)`.
3. Set `APP_ATTEST_APP_ID` to `"<teamID>.<bundleID>"`.
4. Environment must be **production** App Attest (the embedded root pin is
   the production Apple root; sandbox certs chain elsewhere — see limits).

## Env vars

| Env var | Default | Meaning |
|---|---|---|
| `ATTEST_MODE` | `off` | `off` \| `report` \| `require` (unknown values = off; watch startup logs). |
| `ATTEST_STRICT_CLOCK_SKEW` | `60` (seconds) | clock-error tolerance on `exp`/`iat` and cert validity |
| `ATTEST_REQUIRE_ALL` | unset | `true` extends require-mode to unpaired challenges too |
| `PLAY_INTEGRITY_PACKAGE` | unset | expected Android package name; **unset = provider unconfigured** (require mode → 503) |
| `PLAY_INTEGRITY_JWKS_URL` | Google certs endpoint | override for tests / egress proxies |
| `PLAY_INTEGRITY_REQUIRE_LICENSED` | unset | `true` also demands `appLicensingVerdict == LICENSED` when present |
| `APP_ATTEST_APP_ID` | unset | `<teamID>.<bundleID>`; **unset = provider unconfigured** (require mode → 503) |
| `APP_ATTEST_ROOT_CA_PEM` | embedded Apple pin | **TESTS ONLY** — generated test CA. Never set in production. |

## Threat model: what attestation adds — and what it does not

**Adds:**
- Proof the response came from a genuine app binary on hardware with a
  functioning integrity stack (Play: `PLAY_RECOGNIZED` +
  `MEETS_DEVICE_INTEGRITY`; Apple: Secure-Enclave-backed key certified by
  Apple's CA).
- Replay resistance across ceremonies: the verdict/assertion is bound to
  the per-challenge nonce; App Attest's monotonic counter rejects
  re-presented attestations/assertions, surviving restarts.
- A risk signal in `report` mode (`attestation_failed`, weight 40 →
  manual review) and a hard gate in `require` mode.

**Does NOT:**
- Rooted/jailbroken/emulator detection is **probabilistic, not
  absolute**. Determined attackers with kernel-level control can defeat
  or bypass integrity signals; `MEETS_DEVICE_INTEGRITY` is a floor, not a
  guarantee. Attestation raises the cost of injection attacks — it does
  not make a compromised device trustworthy.
- It does not replace vendor-side active liveness (Smile ID SmartSelfie)
  or the passive PAD pipeline; it composes with them (defence in depth).
- Play Integrity's `MEETS_STRONG_INTEGRITY` is NOT currently required —
  the policy checks `MEETS_DEVICE_INTEGRITY` only. Tightening is a config
  decision for a future wave.

## Honest limits

- **End-to-end verification needs real Google/Apple credentials and real
  devices.** The hermetic tests mint synthetic Play-Integrity-shaped JWTs
  with generated keys and build App Attest fixtures against a generated
  test CA; they prove the verification LOGIC (signature checks, claim
  semantics, nonce binding, chain validation, counter monotonicity,
  restart persistence), not interop with Google's/Apple's live services.
  Reconcile the following against production tokens before flipping
  `ATTEST_MODE=require`:
  - the Play verdict's `aud` shape on live tokens (string vs array) and
    the exact `nonce` encoding produced by the client SDK;
  - the App Attest `keyId` derivation used by `DCAppAttestService`
    (this implementation hashes the uncompressed SEC 1 point).
- **The App Attest receipt is presence-checked only.** Receipt risk-metric
  decoding (Apple's receipt fields) is not implemented; attestation
  freshness is bounded by the counter + our challenge TTL instead.
- The Apple root CA pin is sourced from Apple's certificate-authority
  page (URL cited in `attest_apple.go`); ops must re-verify the pin on
  any Apple PKI rotation notice. A root override env var exists for tests
  and must never be set in production.
- Registered App Attest keys and counters restore from snapshots; a
  snapshot loss forces re-enrollment (attestation again) — availability
  cost only, never a security downgrade (fail closed).
- Play Integrity JWKS fetch failures fail closed: in `require` mode a
  Google outage means `ATTESTATION_FAILED` 403s for Play attestations —
  monitor `liveness.attestation.rejected` audit events.

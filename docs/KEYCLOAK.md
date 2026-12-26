# KEYCLOAK — optional alternative staff token issuer

Keycloak (OIDC, RS256) is adopted as an **OPTIONAL alternative issuer of
staff bearer tokens**. It replaces nothing: the in-house HMAC authn
service (`internal/authn`, identity-svc `POST /v1/login`) remains the
primary and only REQUIRED issuer, and member authentication is out of
scope entirely.

Components:

| Piece | Where |
|---|---|
| OIDC bearer-token validator (stdlib-only) | `internal/keycloak/` |
| Composition with the primary verifier | `internal/keycloak/verifier.go` (`NewVerifier` / `NewVerifierFromEnv`) |
| Wiring on the staff-auth path | `cmd/identity/main.go` (`secure()` + startup log) |
| Importable realm (client, roles, bootstrap user) | `deploy/keycloak/realm-staff.json` |
| Compose service (`--import-realm`, healthcheck) | `deploy/docker-compose.yml` (`keycloak`) |
| Edge SSO forward-auth seam (documented optional) | `deploy/caddy/Caddyfile`, `docs/CADDY.md` §2.3 |

## Architecture

```
                     PRIMARY (always on)                       OPTIONAL ALTERNATIVE
staff ──POST /v1/login──▶ identity-svc (authn HMAC,      staff ──OIDC login──▶ Keycloak realm "staff"
                          TOTP MFA, dual-control)                          │ RS256 access token
        │                                                                  │
        ▼ bearer (2-segment)                                               ▼ bearer (3-segment JWT)
  ┌───────────────────────────── RequireAuth (httpsrv) ─────────────────────────────┐
  │  fallbackVerifier:                                                              │
  │    1. try in-house HMAC verifier (primary)                                      │
  │    2. on failure AND JWT-shaped token → internal/keycloak Validator             │
  │       (JWKS from {issuer}/protocol/openid-connect/certs, RS256, exp/nbf/iss/aud)│
  │  verified Claims → context (authn.ClaimsOf) — SAME contract either way          │
  └──────────────────────────────────────────────────────────────────────────────────┘
        ▼
  staff gates / maker-checker (Claims.Actor) / Permify subject mapping — UNCHANGED
```

The Keycloak path produces the platform's native `authn.Claims`
(identity vocabulary), so RequireAuth, dual-control approver checks,
audit attribution and the Permify subject mapping (`user:{actor-email}`)
work unchanged regardless of which issuer minted the token.

## Token flow (Keycloak issuer)

1. Staff authenticate against the realm (standard flow via the staff
   portal, or `grant_type=password` for CLI/dev against client
   `pfaengine-staff`).
2. Keycloak issues a short-lived RS256 access token (5 min) carrying
   `sub`, `preferred_username` (staff email), `iss`, `aud`, `exp`,
   `nbf`, and `realm_access.roles`.
3. The service's `RequireAuth` middleware hands the token to the
   composed verifier: the HMAC verifier rejects it (it is JWT-shaped and
   not HMAC-signed), so the Keycloak `Validator` verifies the signature
   against the realm JWKS and checks `exp`/`nbf`/`iss`/`aud`.
4. Claims are mapped (see table) and placed on the request context.

## Claim and role mapping

| Keycloak | PFAEngine | Notes |
|---|---|---|
| `preferred_username` | `Claims.Actor` | Staff email — the Permify/audit/maker-checker identity. Falls back to `sub` when absent. |
| `sub` | `Claims.Subject` | Keycloak user UUID. |
| `realm_access.roles` → mapping table | `Claims.Roles` | Explicit table ONLY (below); unknown roles dropped. A token with zero mappable staff roles is DENIED. |
| `exp` | `Claims.Exp` | Required; missing/expired → deny. |
| `tenant_id` (optional) | `Claims.TenantID` | The stock realm does not issue it; tenant resolution stays with `TenantMiddleware`. |
| — | `Claims.RSAIDs` | ALWAYS empty: Keycloak staff tokens carry no member self-service scope (fail closed downstream). |
| — | `Claims.Approver1/2` | Empty: dual-control approver 2 presents their own token; no header bridging in strict mode. |

Realm-role mapping table (`internal/keycloak/keycloak.go:realmRoleMap`):

| Keycloak realm role | PFAEngine `authn.Role` | Permify relation (via `permify.StaffRoleRelation`) |
|---|---|---|
| `TENANT_ADMIN` | `TENANT_ADMIN` | `pfa_admin` |
| `ADMIN` | `ADMIN` (legacy alias) | `pfa_admin` |
| `OPS` | `OPS` | `ops` |
| `COMPLIANCE` | `COMPLIANCE` | `compliance` |
| `STAFF` | `STAFF` (legacy alias) | `support` |
| `AUDITOR` | `AUDITOR` | `readonly` |
| anything else (incl. `MEMBER`, `EMPLOYER`, Keycloak defaults like `offline_access`) | — dropped — | — |

Member-facing platform roles are deliberately NOT grantable via
Keycloak; member login stays with identity-svc.

## Configuration

| Env var | Effect |
|---|---|
| `KEYCLOAK_ISSUER` | Realm issuer URL, e.g. `http://keycloak:8080/realms/staff`. **Unset → validator disabled** (compose passes the primary verifier through unchanged; zero behaviour change). |
| `KEYCLOAK_AUDIENCE` | Accepted `aud` — `pfaengine-staff`. Empty accepts any audience (dev convenience only; set it in any shared environment). |

Wiring is one line at the identity service's auth seam
(`cmd/identity/main.go:secure`): `keycloak.NewVerifierFromEnv(v)`
wraps the primary verifier. Services that validate tokens without the
account store (api-gateway etc.) can opt in the same way; they are not
wired in this wave because staff identity is issued and enforced at
identity/member-svc/benefit, and the composition is additive by design.

## Fail-closed semantics

- Every validation failure (bad signature, wrong `iss`/`aud`, expired,
  `nbf` in the future, malformed, non-RS256, unknown `kid`, no mappable
  staff role, no identity claim) DENIES with 401. There is no fail-open
  path.
- **JWKS unreachable while enabled**: Keycloak-issued tokens are denied.
  A 10 s negative cache suppresses fetch storms against a down Keycloak
  (no hot-looping); in-house HMAC tokens are unaffected — the primary
  path never touches Keycloak, so a Keycloak outage never locks out
  primary-issuer staff.
- **Validator disabled** (`KEYCLOAK_ISSUER` unset): the primary verifier
  is returned unchanged — a Keycloak JWT is just another invalid token
  (401). Covered by `TestKeycloakDisabledKeepsStrictPath`.

## JWKS caching and key rotation

- Positive cache: fetched JWKS is trusted for 5 min (`DefaultJWKSRefresh`).
- **Rotation**: a token presenting an unknown `kid` triggers a refresh
  (bounded by the same single-flight), so a realm that rotates keys
  keeps verifying without a service restart. A retired key is rejected
  on the next refresh (covered by `TestKidRotation`).
- **Single-flight**: concurrent verifications on a cold/expired cache
  share one in-flight fetch instead of stampeding the realm endpoint
  (`TestSingleFlightRefresh` asserts exactly one JWKS request under 16
  goroutines).
- HTTP client timeout: 5 s; the caller context is honoured.

## Operations

### Import the realm (compose, dev)

`docker compose up -d keycloak` boots `start-dev --import-realm` and
loads `deploy/keycloak/realm-staff.json` from
`/opt/keycloak/data/import`. Existing realms in the `kcdata` volume are
NOT re-imported — `docker compose down -v` (or delete the realm in the
console) to re-import after editing the file.

> **DEV ONLY**: `start-dev` uses the embedded dev-file store, weak admin
> credentials and relaxed hostname checks. Production runs `start` with
> `KC_DB=postgres`, a real `KC_HOSTNAME` and HTTPS.

`KC_HOSTNAME=http://keycloak:8080` is set deliberately: it makes the
`iss` claim `http://keycloak:8080/realms/staff`, exactly what Go
services validate via `KEYCLOAK_ISSUER` on the compose network. Host
browsers reach the admin console at `http://localhost:8085` (port
mapping; start-dev relaxes hostname checks).

### Bootstrap user

| Field | Value |
|---|---|
| username | `bootstrap.admin` |
| email | `bootstrap.admin@pfa.ng` |
| initial password | `ChangeMe!123` (**temporary** — Keycloak forces a reset at first login) |
| realm role | `TENANT_ADMIN` |
| required action | `CONFIGURE_TOTP` on first login |

Note (verified live): the temporary password and the `CONFIGURE_TOTP`
required action BLOCK direct-access-grant logins until cleared — set a
permanent password (`PUT .../users/{id}/reset-password`,
`temporary=false`) and clear required actions via the admin API before
using `grant_type=password` (browser flows handle both interactively).

Create further staff via the admin console or `kcadm.sh`, assigning
realm roles from the mapping table only.

### Client secret

`pfaengine-staff` imports with the placeholder secret
`CHANGE-ME-pfaengine-staff-secret`. Rotate it immediately in any shared
environment (console → Clients → Credentials, or `kcadm.sh`) and never
commit the real value; the Go validator needs no client secret (it
verifies signatures against JWKS only).

The client also carries an **audience protocol mapper** (`aud` ←
`pfaengine-staff`) — REQUIRED: stock Keycloak 26 access tokens omit
`aud` entirely, and the validator's audience check denies such tokens
(live-found; see §Verification status). Keep the mapper when editing
the client.

### Enable validation on the identity service

```sh
KEYCLOAK_ISSUER=http://keycloak:8080/realms/staff \
KEYCLOAK_AUDIENCE=pfaengine-staff \
./identity   # logs: "keycloak OIDC alternative issuer enabled …"
```

Smoke it:

```sh
TOKEN=$(curl -s http://localhost:8085/realms/staff/protocol/openid-connect/token \
  -d grant_type=password -d client_id=pfaengine-staff -d client_secret=$SECRET \
  -d username=bootstrap.admin -d password=$PASSWORD | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p')
curl -H "Authorization: Bearer $TOKEN" -H "X-Tenant-ID: demo" http://localhost:8081/v1/tenants
```

### Key rotation

Realm → Keys → rotate/add an RS256 key; deactivate the old one. Running
services pick the new `kid` up automatically (unknown-kid refresh);
tokens signed with retired keys start failing on the next cache refresh.

## Verification status — LIVE-verified (2026-12-26)

**Live run completed** against a real Keycloak from the official release
tarball (no container runtime needed, same pattern as the Permify/APISIX
live waves):

- **Versions**: Keycloak 26.0.8 (matches compose's
  `quay.io/keycloak/keycloak:26.0` tag line; tarball
  `keycloak-26.0.8.tar.gz` from GitHub releases, sha1 verified against
  the release asset `d6939c3b290bd900a5cd7d3dfa2f4c95b6bce558`),
  OpenJDK 17.0.20, Go 1.23.4, identity-svc built from this tree.
- **Boot**: `KC_BOOTSTRAP_ADMIN_USERNAME=admin KC_BOOTSTRAP_ADMIN_PASSWORD=admin
  KC_HEALTH_ENABLED=true bin/kc.sh start-dev --http-port=8180
  --hostname=http://127.0.0.1:8180 --import-realm` with
  `deploy/keycloak/realm-staff.json` staged in `data/import`. Log:
  `Realm 'staff' imported`, `Import finished successfully`;
  `:9100/health/ready` → `{"status":"UP"}`.
- **Realm verified via admin API**: all six platform realm roles present
  (TENANT_ADMIN, ADMIN, OPS, COMPLIANCE, STAFF, AUDITOR);
  accessTokenLifespan 300 s, revokeRefreshToken true,
  refreshTokenMaxReuse 0.
- **Live-found bug, fixed**: stock Keycloak 26 access tokens carry NO
  `aud` claim (only `azp`), so the strict audience check denied every
  real token. Fix: an `oidc-audience-mapper` protocol mapper on the
  `pfaengine-staff` client in `realm-staff.json`
  (`included.client.audience=pfaengine-staff`). After re-import the
  direct-grant token carries `aud: "pfaengine-staff"`. (The bootstrap
  user's temporary password + `CONFIGURE_TOTP` required action also
  block direct grant until cleared — expected; done via admin API:
  `reset-password` temporary=false, `requiredActions=[]`.)
- **End-to-end against live identity-svc**
  (`KEYCLOAK_ISSUER=http://127.0.0.1:8180/realms/staff
  KEYCLOAK_AUDIENCE=pfaengine-staff`, `DATABASE_URL` on Postgres 15,
  strict mode):

| Check | Result |
|---|---|
| Real direct-grant Keycloak token → `GET /v1/tenants` | **200** |
| Decoded token: `iss` matches `KEYCLOAK_ISSUER`, `aud=pfaengine-staff`, `realm_access.roles=[TENANT_ADMIN]`, RS256 kid present in JWKS | verified |
| Token from a second client `wrong-aud-client` (`aud=wrong-aud-client`) → same route | **401** |
| No token → same route | 401 |
| In-house HMAC token (`POST /v1/login` bootstrap admin) → same route | 200 (primary issuer untouched) |
| Keycloak **stopped**; warm JWKS cache (same identity process) | 200 for up to the 5 min TTL — documented OIDC semantics: signature validation is offline once keys are cached |
| Keycloak **stopped**; restarted identity (cold JWKS cache) → Keycloak token | **401 fail-closed** (`authn: invalid token`); repeat call denied inside the negative-cache window |
| Keycloak stopped; HMAC token (cold or warm) | 200 — a Keycloak outage never locks out primary-issuer staff |

- **Hermetic test suite** (unchanged, complements the live run): real
  in-test RSA keypairs + httptest JWKS — signature/iss/aud/exp/nbf,
  kid rotation, single-flight, negative cache, role mapping,
  disabled-config pass-through, wired-path integration test.

**Remaining (honest) gap**: the compose healthcheck line and the
oauth2-proxy forward-auth gate (`docs/CADDY.md` §2.3) were exercised
against the bare tarball, not a container build — no container runtime
exists in this sandbox; both are review-validated and cheap to confirm
in CI with `docker compose up keycloak`.

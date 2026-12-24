# PFAEngine — Security Overview (Tranche 11)

This document summarises the shipped security controls: the HTTP middleware
inventory, the authentication flow, the WORM audit trail with dual-control
export, and tenant isolation.

## Middleware inventory (internal/httpsrv)

| Control | Where | Behaviour |
|---|---|---|
| `RequestID` | every service (mounted by `httpsrv.New`) | Propagates/generates `X-Request-ID`, echoes it on the response, forwards to upstreams. |
| `Tenant` | api-gateway `/v1/...`, member-svc `/api/...` | Missing `X-Tenant-ID` → 400 `TENANT_REQUIRED`; otherwise the tenant is pinned into the request context. Health probes stay public. |
| `OptionalAuth` | member-svc | Dev-mode bridge: requests **without** `Authorization` pass; a presented-but-invalid bearer token → 401 `AUTH_INVALID`. Hard enforcement uses `Auth` (below). |
| `Auth` | available to all services | Requires a valid authn-issued bearer token; optional RBAC role checks (403 `FORBIDDEN`). |
| `RateLimit(rps, burst)` | api-gateway (200/400), member-svc (100/200) | Per-client-IP token bucket (stdlib only). Excess → 429 `RATE_LIMITED` in the canonical envelope + `Retry-After: 1`. The gateway also keeps a per-tenant limiter on `/v1/`. |
| `MaxBody(n)` | api-gateway, member-svc (10 MiB) | `Content-Length` above the cap → 413 `BODY_TOO_LARGE`; `http.MaxBytesReader` truncates bodies that over-read anyway. |
| `SecurityHeaders` | api-gateway, member-svc | `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY` on every response; `Cache-Control: no-store` on `/api/...` (tenant data must not be cached). |

All errors use the canonical envelope `{"error", "code"}`.

## Transport security (TLS)

Full model and rotation runbook: **docs/TLS.md**. Summary:

- **Edge:** every `httpsrv`-based service (api-gateway, member-svc) serves
  HTTPS when `TLS_CERT_FILE`/`TLS_KEY_FILE` are set (TLS 1.2+ floor,
  `internal/httpsrv/tls.go`); plaintext with a loud warning is a dev-only
  fallback. Dev certs come from `scripts/gen-dev-certs.sh` (self-signed,
  SANs `localhost`/`*.localhost`/`host.docker.internal`/`gateway`, 825
  days, output git-ignored). Production terminates TLS at the k8s Ingress
  (`deploy/k8s/ingress.yaml`) with cert-manager/Let's Encrypt, or at a
  cloud NLB/ALB with ACM; the gateway can additionally mount the same
  Secret for defence in depth.
- **East-west:** in-cluster HTTP runs behind Cilium WireGuard transparent
  encryption (enabled in `deploy/k8s/cilium/values.yaml`) plus default-deny
  NetworkPolicies; Hubble flow logs are the NDPA audit evidence.
- **Biometric/ML sidecars:** kyc-service (:8105) and ml-serve (:8077)
  require `Authorization: Bearer $KYC_SERVICE_TOKEN` /
  `Bearer $ML_SERVICE_TOKEN` on every route except `/healthz`
  (constant-time compare, 401 JSON envelope otherwise). With
  `KYC_AUTH_REQUIRED`/`ML_AUTH_REQUIRED=true` or `ENV=production` and no
  token configured, the sidecars **refuse to start** (fail-closed); unset
  in dev they start with a loud warning. The Go clients (`internal/ekyc`,
  `internal/mlscore`) read the same env vars and send the token on every
  call; a 401 fails closed (manual review / rules-engine fallback).
- **Grafana → Postgres:** datasource `sslmode` is `disable` in-cluster;
  use `require`/`verify-full` against TLS-enabled Postgres.

## Authentication flow

- `internal/authn` issues HMAC-SHA256-signed session tokens only after
  password **and** TOTP (RFC 6238, pure Go) verification — a valid token
  therefore implies MFA. Accounts carry RBAC roles
  (`TENANT_ADMIN`, `OPS`, `COMPLIANCE`, `MEMBER`, `EMPLOYER`, `AUDITOR`).
- `cmd/identity` exposes login; `httpsrv.Auth` verifies tokens at the edge of
  any service that mounts it. member-svc currently mounts `OptionalAuth`
  (401 on invalid presented tokens) while the identity chain is wired into
  the gateway; the E2E harness asserts the 401 path against the real binary.
- Statement verification codes are HMAC-SHA256 over
  `tenant|rsa|period|closing_kobo` (`internal/statement`), so a tampered
  statement or closing balance fails the round-trip
  (`POST /api/v1/statements/verify`).

### Service auth: benefit claims service (Wave 5)

`cmd/benefit` (payouts move real money) now mounts the platform
verified-claims chain — same order as `cmd/identity` and member-svc:
`appx.TenantMiddleware` (outermost) → `httpsrv.RequireAuth` → mux.
`RequireAuth` is fail-closed: strict mode (default) requires a valid
authn-issued bearer token on every route except the anonymous allowlist,
which is the health/readiness probes (`GET /healthz`, `GET /readyz`)
**only**. `AUTH_DEV_MODE=true` is the dev bridge that reifies the legacy
`X-Actor` / `X-Actor-Role` headers into claims so local dev and the
header-based e2e harnesses keep working; production must never set it
(the api-gateway edge strips those headers from inbound traffic and
re-derives them from the verified token before proxying).

Route policy (`cmd/benefit`):

| Route | Access |
|---|---|
| `GET /healthz`, `GET /readyz` | Public (probes) |
| `POST /v1/claims` | Staff role required (403 `STAFF_REQUIRED`); submitter = verified claims subject (the body's legacy `actor` field is no longer honoured) |
| `POST /v1/claims/{id}/decision` | Staff; approver = verified claims identity, maker-checker (approver ≠ submitter); a body `approver` that contradicts the claims → 403 `APPROVER_MISMATCH` |
| `POST /v1/claims/{id}/instruct-payment` | Staff; audit actor = verified claims identity |
| `POST /v1/claims/{id}/confirm-paid` | Staff; audit actor = verified claims identity |
| `GET /v1/claims/{id}` | Any authenticated caller; non-staff callers are scoped to their **own** claim: the claim's `rsa_id` must be covered by the caller's `rsa_ids` token claim (Wave 6 — resolved from the account→member→RSA linkage at login), or match the legacy subject/actor==`rsa_id` convention (dev bridge / RSA-PIN-subject tokens); else 403 `FORBIDDEN` |
| `POST /v1/death-claims`, `POST /v1/death-claims/{id}/verify-docs`, `POST /v1/death-claims/{id}/approve` | Staff; actor = verified claims subject; approve keeps dual control (approver ≠ submitter, 403 `MAKER_CHECKER`) |
| `GET /v1/death-claims`, `GET /v1/death-claims/{id}` | Staff only |

Member self-service account→RSA mapping (Wave 6):

- The identity service resolves the account→member→RSA linkage at **login
  time** and embeds the result in the signed token claims as `rsa_ids`
  (`[]string`). Design choice: login-time resolution keeps benefit-svc
  (and any future member-scoped reader) stateless — no extra datastore or
  cache on the read path, and the scope is pinned for the token's 8-hour
  lifetime. The alternative (read-time lookup in benefit-svc) was
  rejected: benefit would need a direct DB dependency and every reader
  would re-implement the mapping.
- Linkage data: `auth_account.username` (login email, migration 0012)
  matches `person.email`, and `rsa_account` links the person to their
  RSAs (migration 0001) — the only schema linkage that exists today
  (`internal/authn.PGStore.RSAIDsForAccount`; only `ACTIVE` RSAs are
  returned). An explicit `auth_account.person_id` FK is the planned
  hardening (migration SQL in the Wave-6 report; email is not a stable
  member identifier). Until the member registry persists persons to the
  `person`/`rsa_account` tables, member accounts resolve to an **empty**
  `rsa_ids` list and fail closed (403) — access is never widened.
- Resolution errors (DB down, schema missing) fail CLOSED: the login
  still succeeds but the token carries no `rsa_ids`, so the member simply
  cannot self-serve until the linkage is repaired.
- The legacy convention (claims subject/actor == `rsa_id`) still
  authorizes so the dev bridge and RSA-PIN-subject tokens keep working
  (e2e harnesses unchanged).

Known scoping limitations (deliberately NOT silently widened):

- Member accounts with no resolvable linkage (no `rsa_ids` claim) cannot
  self-serve claim reads and receive 403 — they read through
  staff/member-svc until the linkage data exists.
- Death-claim reads are staff-only: a claim exposes the deceased member's
  data and NOK KYC status, and there is no next-of-kin identity mapping
  to scope by.

Regression coverage: `cmd/benefit/main_test.go`
(`TestStrictModeDualControl`) proves strict mode rejects forged identity
headers without a token (401), gates members out of mutating routes (403
`STAFF_REQUIRED`), and drives maker-checker from the verified claims
subject for both the death-claim approve and the benefit-claim decision
paths. Wave 6 adds `TestClaimReadMemberTokenRSAIDs` (mapped member reads
own claim 200; other-RSA and unmapped members 403; staff read any) and
`internal/authn` coverage for login-time RSA resolution
(`TestLoginEmbedsRSAIDs`, `TestLoginResolverFailsClosed`,
`TestPGStoreRSAResolution` against Postgres).

## WORM audit trail and dual control

- `internal/audit` is an append-only, hash-chained event store:
  `H(n) = sha256(H(n-1) | record)`; there is no update or delete path (WORM,
  SC-02/NFR-05/FR-306). `Verify()` recomputes the whole chain (nightly job).
- **Durable write-through (Wave 6)**: when `DATABASE_URL` is set, services
  attach `store.NewAuditRepo(db)` via `aud.AttachRepo(...)` and every
  `Append` lands atomically in the WORM `audit_event` table — the repo
  assigns the durable `seq`, `prev_hash` and `hash` inside a tenant-scoped
  transaction, so Postgres is authoritative and the in-memory `Store` is a
  projection/cache. Boot recovery: `RestoreAll`/`Restore` (audit-service
  runs `RestoreAll` at boot) plus a lazy per-tenant fast-forward on first
  `Append` replay the durable chains into the projection; durable events
  are merged by `seq`, never duplicated. `VerifyAt` therefore still
  verifies the full chain for the scheduler audit-verify job; `VerifyDB`
  verifies all durable chains directly against Postgres (defence in depth
  behind the WORM triggers — it catches a superuser mutation via
  `session_replication_role='replica'`, the sanctioned 0017 maintenance
  path; covered by `TestAuditRepoTamperDetection`).
- **Chain-fork safety (Wave 6)**: chains are per tenant. Concurrent appends
  to one tenant chain from several services serialize on a
  transaction-scoped advisory lock (`pg_advisory_xact_lock` keyed by
  tenant) taken before the tip read — `SELECT ... FOR UPDATE` cannot lock
  an empty chain's first append, and SERIALIZABLE would only add retry
  loops. Projections stay convergent via a read-through refresh around
  each write-through (`LoadEventsAfter`), so one service's `VerifyAt`
  never false-alarms on another service's commits. Write-through failures
  never break the hot path: they are reported via `audit.OnError` and the
  event stays in the local chain (degraded mode); the next boot restore
  reconciles because the durable chain is authoritative. Hash fidelity
  across the JSONB round trip is preserved by canonicalizing the `after`
  payload at hash time and truncating timestamps to timestamptz
  microsecond precision (`audit.ComputeHash`).
- **Database-layer WORM enforcement** (`db/migrations/0013_worm_ledger.sql`):
  `BEFORE UPDATE OR DELETE` triggers reject mutation on all five WORM tables
  — `ledger_entry`, `ledger_posting`, `audit_event`, `kyc_record`,
  `statement_record`. Row triggers bind *every* role including the table
  owner and superusers, closing the gap where the earlier
  `REVOKE ... FROM PUBLIC` was void because services connected as the
  `postgres` superuser. Corrections are append-only: ledger reversals are
  new entries (`reversal_of`), KYC/statement corrections are new rows
  (docs/RUNBOOK-DB.md).
- **Database role split** (0013): request-serving Go services connect as
  `pfaengine_app` — LOGIN, DML-only, `UPDATE`/`DELETE` revoked on the five
  WORM tables (defence in depth behind the triggers). The `postgres`
  superuser is retained for DDL only (`cmd/migrate`, analytics-run);
  Debezium CDC can use the dedicated `pfaengine_replication` role
  (REPLICATION + SELECT on the published tables). Operational details,
  bootstrap, and rotation: docs/RUNBOOK-DB.md.
- Export (`GET /api/v1/audit/export`) is dual-controlled: `X-Approver-1` and
  `X-Approver-2` must be present and **distinct**, else 403
  `DUAL_CONTROL_REQUIRED`. The response includes the tenant's event slice
  plus the live chain-integrity result (`chain_valid`).
- Maker-checker is enforced on recon exception resolution
  (`POST /api/v1/recon/exceptions/{id}/resolve`, resolver identity via
  `X-Actor`, double-resolve → 409), on claims decisions, and on returns.

## Tenant isolation (NFR-10)

- Every API route is tenant-scoped: the tenant middleware rejects unscoped
  requests, and handlers read the tenant only from the request context
  (`httpsrv.TenantOf`), never from client-supplied body fields.
- Domain stores key every record by tenant (members, KYC tokens, recon
  exceptions, audit events, ledger accounts); cross-tenant reads are not
  representable in the repository interfaces.
- `GET /api/v1/audit/export?tenant=...` rejects a query tenant that
  disagrees with the header tenant (403 `TENANT_MISMATCH`).
- PII minimisation: NIN/BVN are verified via the provider facade and
  persisted hash-only (tokenized); KYC records never store raw identity
  numbers.

## Webhook signature verification (WhatsApp, INT-07)

- `POST /webhooks/whatsapp` (notification-service) accepts a delivery only
  when `X-Hub-Signature-256` recomputes as
  `"sha256=" + hex(HMAC-SHA256(body, WHATSAPP_APP_SECRET))` under a
  constant-time comparison (`vendors.Client.VerifyWebhookSignature`); any
  mismatch, malformed prefix, or missing header → 401 `BAD_SIGNATURE`. An
  unset app secret fails closed — verification can never pass.
- The GET subscription handshake requires `hub.mode=subscribe` and an exact
  `hub.verify_token` match before the challenge is echoed; an unset
  configured token also fails closed (403).
- Webhook routes bypass the tenant-header middleware (Meta sends none) but
  are gated by the tenant's `whatsapp` feature flag (403 when explicitly
  disabled), and bodies are capped at 1 MiB via `http.MaxBytesReader`.
- Outbound sends authenticate to the Graph API with a Bearer token;
  secrets arrive only via environment variables, never config files.

## API contract validation

`internal/httpsrv/openapi_check.go` parses `api/openapi.yaml` and diffs the
documented operations against the exported route tables (`Routes()`) of
member-svc and the api-gateway. The tests fail on any
documented-but-unimplemented or implemented-but-undocumented route; each
whitelisted exception names the owning binary. This keeps the public
contract and the shipped surface from drifting.

## Verification

- `sh scripts/e2e.sh` — full lifecycle E2E incl. 400/401/403/409 security
  probes, statement HMAC round-trip, and dual-control audit export.
- `sh scripts/smoke.sh` — Tranche 8 smoke (still green).
- `go test ./...` — unit + handler + contract tests (see
  `internal/httpsrv/middleware_test.go` for 429/413/header coverage).

## Secrets & environment management

All runtime configuration arrives via environment variables; secrets are
never read from config files, images, or source. The canonical reference is
`.env.example` at the repo root (copy to `.env` for local dev). `.env` and
`.env.*` are git-ignored (`!.env.example` negation keeps the template
tracked) — **committing a real `.env` is a reportable incident**.

### Fail-closed boot policy

Services refuse to boot in production when a required secret is missing
(`log.Fatal` at startup). `AUTH_DEV_MODE=true` is the only switch that
permits built-in development defaults (e.g. the statement signing secret in
`cmd/statement`, the KYC hash salt); every fallback logs a loud warning at
boot. `AUTH_DEV_MODE` must **never** be set in staging or production.
Vendor adapters behave analogously: without their credentials the service
falls back to deterministic mock providers (dev/test only — mocks must
never serve production traffic).

### Secret inventory

| Variable | Purpose | Rotation | Storage requirement |
|---|---|---|---|
| `DATABASE_URL` | Postgres DSN (embeds DB password) | Rotate DB role password quarterly + on any suspected leak; rolling restart | Secret manager; never in compose files for shared envs |
| `POSTGRES_PASSWORD` | Dev compose DB password; source for the Debezium connector | With `DATABASE_URL` | Secret manager outside local dev |
| `SIGNING_SECRET` | HMAC session-token signing (identity/member-svc/gateway) | Rotating invalidates all sessions — schedule off-peak, dual-run not supported | K8s Secret / vault; ≥32 random bytes |
| `STATEMENT_SIGNING_SECRET` | HMAC statement verify codes (statement, member-svc) | Rotate breaks verify of previously issued statements — re-issue or accept invalidation; keep old value read-only for one verification window if required | K8s Secret / vault; fail-closed without `AUTH_DEV_MODE` |
| `KYC_HASH_SALT` | Salt for persisted NIN/BVN hashes | Rotation invalidates duplicate-detection across existing records — plan a re-hash migration; effectively fixed per environment | K8s Secret / vault |
| `BOOTSTRAP_ADMIN_PASSWORD` | First-boot admin provisioning | Rotate immediately after first login; unset after bootstrap | Secret manager; short-lived |
| `STORAGE_SVC_TOKEN` / `STORAGE_TOKEN` | storage-svc service auth | Quarterly; rolling restart both services | K8s Secret / vault |
| `STORAGE_PRESIGN_SECRET` | Signs pre-signed URLs | Rotation invalidates outstanding pre-signed URLs (short TTL by design) | K8s Secret / vault |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | Object-store credentials (MinIO in dev) | Quarterly; prefer IAM-style short-lived creds where available | Secret manager; never the dev MinIO defaults in prod |
| `SMILE_ID_API_KEY` (+ `SMILE_ID_PARTNER_ID`) | Smile ID SmartSelfie/verification | Per vendor console; dual-adapter design tolerates a disable during rotation | Vendor creds vault; canonical `SMILE_ID_*` names (legacy `SMILEID_*` deprecated) |
| `DOJAH_SECRET_KEY` (+ `DOJAH_APP_ID`) | Dojah NIN/BVN aggregator | Per vendor console | Vendor creds vault |
| `TERMII_API_KEY`, `AT_API_KEY` | SMS/USSD vendors | Per vendor console; unset disables the channel cleanly | Vendor creds vault |
| `WHATSAPP_ACCESS_TOKEN` / `WHATSAPP_APP_SECRET` / `WHATSAPP_VERIFY_TOKEN` | WhatsApp Cloud API send + webhook signature verification | Token per Meta app cycle; app secret rotation requires updating the Meta app + service together (webhook verify fails closed) | Vendor creds vault |
| `REMITA_API_KEY` (+ `REMITA_MERCHANT_ID`) | Remita collections | Per Remita integration team | Vendor creds vault |
| `ERPNEXT_API_KEY` / `ERPNEXT_API_SECRET` | Payroll/ERP integration | Rotate via ERPNext user API keys | Vendor creds vault |
| `PENCAP_API_KEY`, `RTS_API_KEY`, `PSSP_API_KEY` (+ `*_PFA_CODE`, `*_BASE_URL`) | PenCom/regulatory rails | Per counterparty onboarding docs; required before go-live of each rail | Vendor creds vault |
| `GRAFANA_ADMIN_PASSWORD` | Dashboards admin | Rotate at deploy; SSO recommended | K8s Secret |

Non-secret config (`KAFKA_BROKERS`, `*_BASE_URL`, `S3_REGION`,
`TEMPORAL_*`, `I18N_DIR`, tenant/locale knobs, thresholds) may live in
plain environment/ConfigMaps; see `.env.example` for the full grouped list.

### Kubernetes delivery (recommendation)

Deliver secrets as K8s Secrets mounted via `envFrom: secretRef` (never as
ConfigMaps, never baked into images). Near-term: adopt
**ExternalSecrets** (backed by Vault/AWS SM) or **SealedSecrets** so no
plaintext secret manifests enter Git. Enable encryption-at-rest for etcd
and restrict RBAC on `secrets` in every namespace.

### Production go-live vendor-credential checklist

1. Every `[REQUIRED-PROD]` variable in `.env.example` is set from the
   secret manager; `AUTH_DEV_MODE` is unset/`false`.
2. Real Smile ID + Dojah credentials present (≥2 live aggregators, INT-02)
   and mocks confirmed disabled; canonical `SMILE_ID_*` names used.
3. `SIGNING_SECRET`, `STATEMENT_SIGNING_SECRET`, `KYC_HASH_SALT` are
   unique per environment and ≥32 random bytes.
4. Database/MinIO/Grafana defaults (`pfaengine`, `minioadmin`, etc.)
   replaced everywhere, including the Debezium connector registration
   (`CONNECTOR_DB_PASSWORD`/`POSTGRES_PASSWORD` at register time).
5. Webhook secrets (`WHATSAPP_APP_SECRET`, `WHATSAPP_VERIFY_TOKEN`) set —
   verification fails closed without them.
6. No `.env` file, rendered `postgres-source.json`, or vendor key exists
   in Git history (`git log -p` / secret scanning before release).

# PERMIFY — staff authorization policy plane

Permify (Google-Zanzibar-style ReBAC) is adopted as the **policy plane
for STAFF authorization**. It replaces nothing today: in-process RBAC
(verified claims + `authn.Claims.HasStaffRole`) remains the default, and
member self-service stays claim-based (`OwnsRSA`) — out of Permify's
scope by design.

Components:

| Piece | Where |
|---|---|
| Authorization model (DSL) | `deploy/permify/schema.perm` |
| Zero-dep REST client + Authorizer seam | `internal/permify/` (`permify.go`, `authorizer.go`) |
| Staff-role Syncer (live relationship writes) | `internal/permify/syncer.go` (Wave 21) |
| Choke-point middleware + wiring | `cmd/member-svc/main.go` (`authzMiddleware`, `permifyRoute`) |
| Choke-point middleware (Wave 21 coverage) | `cmd/employer-portal/authz.go`, `cmd/benefit/authz.go` |
| Staff-role mutation wiring | `cmd/identity/main.go` (`SyncStaffRoles` on both account-creation paths) |
| Maker-checker `creator` writes | `cmd/member-svc/{onboarding,ekyc,innovate2,rails}.go` (`grantCreator`) |
| Compose service | `deploy/docker-compose.yml` (`permify`) |
| K8s manifests | `deploy/k8s/permify.yaml` |
| Seed script | `scripts/permify-seed.sh` |

## Model rationale

`organization` is the tenant; staff membership is a role relation on the
org (`pfa_admin`, `ops`, `compliance`, `support`, `readonly` — mirroring
`internal/authn` roles `TENANT_ADMIN`, `OPS`, `COMPLIANCE`, `STAFF`,
`AUDITOR`). Resources mirror the staff route families: `rsa_account`,
`employer`, `ledger_journal`, `payroll_batch`, `benefit_claim`,
`kyc_case`. `kyc_case#agent` is the assigned-agent relation from
casemgmt auto-assignment.

## Permission map (route family → permission → roles)

| Route family | Permission | Roles (Permify relations) | Failure class |
|---|---|---|---|
| `GET /api/v1/payroll/*` (PSSP export etc.) | `payroll_batch#read` | pfa_admin, ops, compliance, readonly | read (fail-open) |
| `POST /api/v1/payroll/*` (ERPNext sync, schedule push, PSSP import) | `payroll_batch#post` | (pfa_admin or ops) not creator | move-money (**fail-closed**) |
| `GET /api/v1/claimsfast/packs` | `benefit_claim#read` (family entity `benefit_claim:claimsfast`) | all staff roles | read |
| `POST /api/v1/claimsfast/packs` | `benefit_claim#review` (family entity `benefit_claim:claimsfast`) | pfa_admin, ops, compliance | read-class |
| `POST /api/v1/claimsfast/complete` (payout) | `benefit_claim#payout` on the **per-pack** entity `benefit_claim:cf-NNNNNN` — checked in the `claimsComplete` handler (`claimsfastPayoutGate`), NOT the middleware, because the pack ID lives in the request body (`rsa_id` + `item`), not the path. The pack is resolved via the same tenant+RSA lookup `Complete` uses. | (pfa_admin or ops) not creator | move-money (**fail-closed** — an unresolvable pack denies with 403) |
| `POST /api/v1/onboarding/{id}/approve` | `kyc_case#approve` | (pfa_admin or compliance) not creator | approve (**fail-closed**) |
| `POST /api/v1/ekyc/sessions/{id}/decide` | `kyc_case#approve` | (pfa_admin or compliance) not creator | approve (**fail-closed**) |
| `POST /api/v1/ekyc/sessions/{id}/override` | `kyc_case#override` | pfa_admin | approve (**fail-closed**) |
| `GET /api/v1/audit/export` | `ledger_journal#export` | pfa_admin, compliance | approve (**fail-closed**) |
| RSA reads/adjustments, employer manage | `rsa_account#view/adjust`, `employer#read/manage` | per schema | not yet middleware-mapped (in-handler checks remain) |

Wave 21 extended the same choke point to two more services
(`cmd/employer-portal/authz.go`, `cmd/benefit/authz.go`):

| Service | Route | Permission | Roles (Permify relations) | Failure class |
|---|---|---|---|---|
| employer-portal | `POST /v1/employers/{id}/penalties/settle` | `ledger_journal#post` | pfa_admin, ops | settle (**fail-closed**) |
| employer-portal | `POST /v1/employers/{id}/pcc/applications/{appId}/review` | `employer#manage` | pfa_admin, ops | approve (**fail-closed**) |
| employer-portal | `POST /v1/employers/{id}/group-life/{policyId}/verify` | `employer#manage` | pfa_admin, ops | approve (**fail-closed**) |
| benefit | `POST /v1/claims` | `benefit_claim#review` | pfa_admin, ops, compliance | read-class (fail-open) |
| benefit | `POST /v1/claims/{id}/decision` + `/pencom-decision` | `benefit_claim#approve` | (pfa_admin or ops) not creator | approve (**fail-closed**) |
| benefit | `POST /v1/claims/{id}/instruct-payment` + `/confirm-paid` | `benefit_claim#payout` | (pfa_admin or ops) not creator | move-money (**fail-closed**) |
| benefit | `POST /v1/death-claims`, `.../verify-docs`, `.../pencom-submit` | `benefit_claim#review` | pfa_admin, ops, compliance | read-class (fail-open) |
| benefit | `GET /v1/death-claims[/{id}]` | `benefit_claim#read` | all staff roles | read (fail-open) |
| benefit | `POST /v1/death-claims/{id}/approve`, `.../pencom-decision` | `benefit_claim#approve` | (pfa_admin or ops) not creator | approve (**fail-closed**) |

`GET /v1/claims/{id}` (benefit) is member-facing and deliberately NOT
classified — member self-service stays claim-based (`OwnsRSA`).
employer-portal has no verified-claims chain (pre-existing gap: handlers
trust the `X-Actor` staff header), so its middleware derives the Permify
subject from that same header convention; anonymous requests pass
through. Do not read this as widening trust — enforce mode there gates
on graph membership of the identity the handlers already act on.

Only the curated families above are middleware-mapped
(`permifyRoute`); everything else keeps its existing in-handler
in-process checks. Coverage is widened deliberately, never silently.

## Maker-checker: Permify vs in-code dual control (honest note)

The schema expresses maker-checker as Zanzibar **set-exclusion**: each
approval resource carries a `creator` relation and
`permission approve = (org.pfa_admin or org.compliance) not creator`
(likewise `payout`/`post`). NOTE: Permify's DSL does NOT support
attribute negation (`not <attribute>`) — verified live against v1.7.2
(parser error "no prefix parse function for NOT") — which is why this is
a relation, not the earlier `is_creator` ABAC attribute. Wave 21 wires
the write side: approval-resource creation sites in member-svc
(onboarding case open, eKYC session start, claimsfast pack open,
payroll schedule sync/import) record `ent#creator@user:{actor}` via
`permify.Syncer.GrantCreator` — best-effort-with-audit, never fatal to
the request. **The in-code dual control remains PRIMARY**:
`dualControlApprovers` in `cmd/member-svc/main.go` derives both
approver identities from verified claims (approver 2 presents their own
session token) and the audit chain records both. Permify is the
*role/policy plane* — it answers "does this actor hold a role that may
approve, and are they not the creator" — while the code remains the
*evidence plane* for two-person-integrity. Do not delete in-code dual
control when Permify is enforced; PenCom audit reads the code path, not
Permify's graph.

## Bootstrap / runbook

1. **Start the service**: `docker compose up -d permify` (or apply
   `deploy/k8s/permify.yaml`; provision the `permify` database first —
   compose one-time: `docker compose exec postgres psql -U postgres -c
   "CREATE DATABASE permify"`).
2. **Load the schema** (per tenant — Permify tenants map 1:1 to
   platform tenants). Tenants are IMPLICIT on OSS Permify v1.7.2: there
   is no tenant-create endpoint — the first schema write
   auto-materializes the tenant.
3. **Seed relationships** from existing staff records
   (`authn_accounts` roles in Postgres, migration `0012_auth.sql`):
   grant each staff account the org role relation matching its
   `internal/authn` role.
4. **Point the services at it**: `PERMIFY_URL=http://permify:3476`
   (default mode `shadow`; set `PERMIFY_MODE=enforce` when ready).
   Wave 21 stages this by default: compose (`member-svc`,
   `employer-portal`, `benefit`, `identity`) and
   `deploy/k8s/services.yaml` now ship `PERMIFY_URL` +
   `PERMIFY_MODE: shadow` out of the box, so a fresh deployment runs
   Phase 1 (shadow) with enforce as a `.env`/manifest opt-in.

Seed script: **`scripts/permify-seed.sh`** — loads the schema per
tenant and seeds the staff role relationships from `authn_accounts`
(maps `internal/authn` roles to the org relations above). Idempotent:
schema writes create immutable versions (re-runs are content no-ops);
relationship writes are upsert-semantics server-side (snap tokens).
Run it with `sh scripts/permify-seed.sh` (some workspace mounts are
noexec, so invoke via `sh` rather than `./`). Env:

- `PERMIFY_URL` (default `http://localhost:3476`)
- `DATABASE_URL` (staff source; default compose DSN)
- `SCHEMA_FILE` (default `deploy/permify/schema.perm`)

Role churn is event-driven thereafter (Wave 21): the staff-role
mutation points in `cmd/identity/main.go` (`POST /v1/staff` and
`POST /v1/accounts` — the two account-creation/role-assignment paths;
no role-update endpoint exists today) call
`permify.Syncer.SyncStaffRoles`, which grants the relations for roles
newly held and DELETES the relations for roles no longer held (the
Permify user ID is the staff account email — the subject the
authorizers check via `claims.Actor`, matching this seed script).
Syncs are best-effort-with-audit: failures are logged and audited
(`permify.staff_roles.sync_failed`) but never fail onboarding; in
`PERMIFY_MODE=enforce` a failed sync additionally logs a prominent
DIVERGENCE warning because the live policy plane's graph is then stale.
Relationship writes/deletes also invalidate the decision cache.

## Migration path

1. **Phase 0 — off** (`PERMIFY_URL` unset): `InProcessAuthorizer`,
   middleware is a passthrough, zero behavior change. Remains the
   default outside compose/k8s (local `go run`, hermetic tests).
2. **Phase 1 — shadow** (`PERMIFY_URL` set, `PERMIFY_MODE` unset or
   `shadow`): decisions computed and divergences logged
   (`member-svc: authz shadow ...`), never enforced. *Compose/k8s
   default since Wave 21.* Run ≥2 weeks across a payroll cycle;
   investigate every divergence line before Phase 2.
3. **Phase 2 — enforce** (`PERMIFY_MODE=enforce`): Permify verdicts are
   live per the failure-class policy below. Rollback = unset
   `PERMIFY_MODE` (back to shadow) or `PERMIFY_URL` (back to Phase 0).

## Failure modes

| Failure | Read class | Approve / settle / move-money class |
|---|---|---|
| Permify down/timeout (500ms, `PERMIFY_TIMEOUT`) | fall back to in-process RBAC (`permify-failopen`) | **DENY** — 503 `AUTHZ_UNAVAILABLE` (`permify-failclosed`) |
| Permify denies | 403 `FORBIDDEN` (enforce) / logged (shadow) | 403 `FORBIDDEN` (enforce) / logged (shadow) |
| `PERMIFY_URL` unset | in-process RBAC (current behavior) | in-process RBAC (current behavior) |
| Malformed `PERMIFY_TIMEOUT`/`PERMIFY_CACHE_TTL` | defaults (500ms/10s) + logged warning | same |

Money and approvals NEVER proceed on a policy-plane outage when Permify
is configured — this is the documented ApprovalGate behavior.

## Cache semantics & revocation SLA

Wave 31 hardened the decision cache (the choke-point middleware was
paying one Permify `permissions/check` HTTP call per request; hot staff
routes now absorb repeats in-process):

- Only **allow** decisions are cached (TTL default **10s** — tightened
  from 30s in Wave 31 — `PERMIFY_CACHE_TTL`; an explicit **`0` disables
  the cache** for revocation-critical rollouts at full check QPS);
  denials are never cached, so a fresh grant takes effect on the very
  next check.
- Relationship writes/deletes **invalidate the whole cache immediately**
  (`WriteRelationship`/`DeleteRelationship`), so local revocations are
  instant.
- **Worst-case revocation delay for changes made OUTSIDE the client**
  (another pod, direct API): ≤ cache TTL — i.e. **≤10s at the default,
  and ≤30s even if operators raise the TTL back to the pre-Wave-31
  value**. Do not configure `PERMIFY_CACHE_TTL` above 30s: that is the
  documented revocation-SLA envelope.
- Cache keys include tenant, entity, permission, subject, and the ABAC
  context (two requests differing only in check-context attributes never
  share an entry). The client never pins `snap_token`s (checks run at
  "latest"), so the TTL is the only staleness bound.
- **Metrics**: `Client.CacheStats()` returns cumulative allow-cache
  hits/misses (process-local, like the cache). A healthy hot-route
  deployment should show a high hit ratio; zero hits with climbing
  misses means the cache was disabled (`PERMIFY_CACHE_TTL=0`), the TTL
  collapsed, or relationship-write invalidations are churning.

## Status — Wave 21 (Permify completion)

What Wave 21 added:

- **Live relationship writes on staff-role changes** —
  `internal/permify/syncer.go` (`Syncer.SyncStaffRoles`) reconciles the
  organization role relations from `cmd/identity` staff-role mutation
  points (`POST /v1/staff`, `POST /v1/accounts`): grants for roles newly
  held, DELETEs for roles no longer held. Best-effort-with-audit — never
  fatal to onboarding; a failed sync in `PERMIFY_MODE=enforce` logs a
  prominent DIVERGENCE warning.
- **Maker-checker creator relation** — the schema models maker-checker
  as set-exclusion (`not creator`; Permify's DSL has no attribute
  negation, verified live on v1.7.2). Approval-resource creation sites
  in member-svc (onboarding case open, eKYC session start, claimsfast
  pack open, payroll schedule ERPNext-sync/PSSP-import) record
  `ent#creator@user:{actor}` via `Syncer.GrantCreator` — fail-soft and
  audited like the role sync. Claimsfast granularity: the payout route
  (`POST /api/v1/claimsfast/complete`) is enforced PER PACK — the
  pack ID is in the request body (`rsa_id`), not the path, so the
  middleware classifier deliberately skips that route and the
  `claimsComplete` handler resolves the pack (same tenant+RSA lookup
  `Complete` uses) and checks `benefit_claim:{cf-NNNNNN}#payout`
  (`claimsfastPayoutGate` → shared `permifyGate`), the entity the
  creator tuple was written against. The creator set-exclusion therefore
  fires for real: a pack's creator is denied completing it in enforce
  mode. Pack open/list stay family-level (`benefit_claim:claimsfast`)
  in the middleware — no per-pack ID exists at open time (the pack is
  created by that call) and list is family-wide by definition. Mode
  contract is identical to the middleware: shadow logs and never blocks;
  enforce FAILS CLOSED (403) when the pack cannot be resolved;
  `PERMIFY_URL` unset is a passthrough. In-code dual control is
  unaffected and remains primary.
- **Coverage extension** — `cmd/employer-portal` and `cmd/benefit` each
  gained the authz choke point over their staff approval families
  (tables above), same env selection and passthrough-when-unconfigured
  behavior; handlers untouched.
- **Shadow staged in deploy** — compose and k8s now ship
  `PERMIFY_URL=http://permify:3476` + `PERMIFY_MODE=shadow` for
  member-svc, employer-portal, benefit, and identity, so a fresh
  deployment runs Phase 1 (shadow) by default with enforce as a
  `.env`/manifest opt-in (`PERMIFY_MODE=enforce`).
- **PII boundary** — only staff identities (account email / actor) are
  written to Permify as `user:{id}` subjects; no member data.

## Live verification — Wave 21

Verified end-to-end against a REAL Permify v1.7.2 server (official
release binary, checksum-verified, Postgres-backed, run in the dev
sandbox). Two schema/client defects were found and fixed by this
verification — httptest fakes could not have caught either:

1. **DSL `not <attribute>` unsupported** — the original schema used
   `and not is_creator` (boolean attribute negation); the live parser
   rejected it (`no prefix parse function for NOT`). Replaced with
   Zanzibar set-exclusion: `relation creator @user` +
   `(roles) not creator`. Live checks: admin `approve` ALLOWED, creator
   DENIED, random DENIED (benefit_claim#approve, tenant acme).
2. **Data API path corrected** — relationships write/delete is
   `/v1/tenants/{t}/relationships/write|delete` on OSS v1.7.2; the
   `/data/relationships/*` form 404s. Tenants are implicit (no
   create-tenant endpoint; schema write materializes the tenant).

Verification matrix (all live, all passing):

| Layer | Check | Result |
|---|---|---|
| Schema | `schemas/write` set-exclusion model | version accepted |
| Data | relationship write + delete + read paths | snap_tokens issued |
| Client | `TestLivePermifySmoke` (`PERMIFY_LIVE_URL`-gated) | allow/deny/exclusion + cache invalidation on delete |
| Middleware (enforce) | role-holder → passes to business layer (`DUAL_CONTROL_REQUIRED` from in-code dual control — primary enforcement intact) | PASS |
| Middleware (enforce) | no-role staff → `403 FORBIDDEN permify: export on ledger_journal:journal denied` | PASS |
| Fail-closed | policy plane down → `503 AUTHZ_UNAVAILABLE` after the allows-only cache TTL (was 30s in that run; default now 10s) | PASS |
| Shadow | divergence logged, request passes through: `authz shadow GET /api/v1/audit/export (ledger_journal#journal export): permify=false inprocess=true` | PASS |

Note: the allows-only TTL cache means a *cached allow* survives an
outage for up to `PERMIFY_CACHE_TTL` (default 10s since Wave 31, 30s at
the time of the Wave-21 live run) — denials are never cached. This is
the documented revocation SLA, not a fail-closed violation.

## Status — Wave 31 (decision-cache performance)

- **Default TTL 30s → 10s** (`PERMIFY_CACHE_TTL`), halving the average
  staleness of out-of-band revocations while keeping the in-process
  absorption of repeated checks on hot staff routes. Worst-case
  revocation delay is the TTL — documented envelope ≤30s.
- **`PERMIFY_CACHE_TTL=0` disables the cache** (explicit escape hatch;
  malformed/negative values still fail closed to the default with a
  logged warning).
- **`Client.CacheStats()`** exposes cumulative hits/misses for
  observability.
- Tests: `cache_wave31_test.go` covers disable=0 (every check reaches
  the server, stats report 0/0 honestly), hit/miss counting, the TTL
  parser, and the new default. All Wave-21 authorizer/syncer tests and
  the hermetic fake-Permify matrix stay green. The **live matrix WAS
  re-run this wave** (2026-12-27): `TestLivePermifySmoke` PASS against a
  real Permify **1.7.2** server (re-downloaded release binary,
  Postgres-backed) — schema write, relationship write/delete,
  set-exclusion maker-checker, and cache invalidation on delete all
  green with the Wave-31 cache in place.

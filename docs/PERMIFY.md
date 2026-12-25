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
| Zero-dep REST client + Authorizer seam | `internal/permify/` |
| Choke-point middleware + wiring | `cmd/member-svc/main.go` (`authzMiddleware`, `permifyRoute`) |
| Compose service | `deploy/docker-compose.yml` (`permify`) |
| K8s manifests | `deploy/k8s/permify.yaml` |
| Seed runbook skeleton | below (`scripts/permify-seed.sh`) |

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
| `POST /api/v1/payroll/*` (ERPNext sync, schedule push, PSSP import) | `payroll_batch#post` | (pfa_admin or ops) and not is_creator | move-money (**fail-closed**) |
| `GET /api/v1/claimsfast/packs` | `benefit_claim#read` | all staff roles | read |
| `POST /api/v1/claimsfast/packs` | `benefit_claim#review` | pfa_admin, ops, compliance | read-class |
| `POST /api/v1/claimsfast/complete` (payout) | `benefit_claim#payout` | (pfa_admin or ops) and not is_creator | move-money (**fail-closed**) |
| `POST /api/v1/onboarding/{id}/approve` | `kyc_case#approve` | (pfa_admin or compliance) and not is_creator | approve (**fail-closed**) |
| `POST /api/v1/ekyc/sessions/{id}/decide` | `kyc_case#approve` | (pfa_admin or compliance) and not is_creator | approve (**fail-closed**) |
| `POST /api/v1/ekyc/sessions/{id}/override` | `kyc_case#override` | pfa_admin | approve (**fail-closed**) |
| `GET /api/v1/audit/export` | `ledger_journal#export` | pfa_admin, compliance | approve (**fail-closed**) |
| RSA reads/adjustments, employer manage | `rsa_account#view/adjust`, `employer#read/manage` | per schema | not yet middleware-mapped (in-handler checks remain) |

Only the curated families above are middleware-mapped
(`permifyRoute`); everything else keeps its existing in-handler
in-process checks. Coverage is widened deliberately, never silently.

## Maker-checker: Permify vs in-code dual control (honest note)

The schema expresses maker-checker as an ABAC attribute:
`permission approve = (org.pfa_admin or org.ops) and not is_creator`,
where `is_creator` is supplied in the check context
(`CheckRequest.Context`). **The in-code dual control remains PRIMARY**:
`dualControlApprovers` in `cmd/member-svc/main.go` derives both
approver identities from verified claims (approver 2 presents their own
session token) and the audit chain records both. Permify is the
*role/policy plane* — it answers "does this actor hold a role that may
approve" — while the code remains the *evidence plane* for
two-person-integrity. Do not delete in-code dual control when Permify is
enforced; PenCom audit reads the code path, not Permify's graph.

## Bootstrap / runbook

1. **Start the service**: `docker compose up -d permify` (or apply
   `deploy/k8s/permify.yaml`; provision the `permify` database first —
   compose one-time: `docker compose exec postgres psql -U postgres -c
   "CREATE DATABASE permify"`).
2. **Load the schema** (per tenant — Permify tenants map 1:1 to
   platform tenants).
3. **Seed relationships** from existing staff records
   (`authn_accounts` roles in Postgres, migration `0012_auth.sql`):
   grant each staff account the org role relation matching its
   `internal/authn` role.
4. **Point member-svc at it**: `PERMIFY_URL=http://permify:3476`
   (default mode `shadow`; set `PERMIFY_MODE=enforce` when ready).

Seed-script skeleton — **extract to `scripts/permify-seed.sh`** (owned
by the scripts/ track; provided here verbatim):

```bash
#!/usr/bin/env bash
# permify-seed.sh — load schema + seed staff role relationships.
# Idempotent: schema writes create versions; relationship writes are
# upsert-semantics server-side (snap tokens). Env:
#   PERMIFY_URL (default http://localhost:3476)
#   DATABASE_URL (staff source; default compose DSN)
set -euo pipefail
PERMIFY_URL="${PERMIFY_URL:-http://localhost:3476}"
DATABASE_URL="${DATABASE_URL:-postgres://postgres:pfaengine@localhost:5432/pfaengine?sslmode=disable}"
SCHEMA="${SCHEMA_FILE:-deploy/permify/schema.perm}"

tenants=$(psql "$DATABASE_URL" -Atc "SELECT DISTINCT tenant_id FROM authn_accounts")
for t in $tenants; do
  # 1) schema (immutable versions; re-runs are no-ops content-wise)
  jq -n --arg s "$(cat "$SCHEMA")" '{schema:$s}' \
    | curl -sf -X POST "$PERMIFY_URL/v1/tenants/$t/schemas/write" \
        -H 'Content-Type: application/json' -d @- >/dev/null
  # 2) staff role relationships: map internal/authn roles to org relations
  psql "$DATABASE_URL" -AtF'|' -c \
    "SELECT email, unnest(roles) FROM authn_accounts WHERE tenant_id='$t'" |
  while IFS='|' read -r email role; do
    rel=""
    case "$role" in
      TENANT_ADMIN|ADMIN) rel=pfa_admin ;;
      OPS)                rel=ops ;;
      COMPLIANCE)         rel=compliance ;;
      STAFF)              rel=support ;;
      AUDITOR)            rel=readonly ;;
      *) continue ;; # MEMBER/EMPLOYER are not staff
    esac
    jq -n --arg t "$t" --arg rel "$rel" --arg u "$email" \
      '{metadata:{schema_version:"",snap_token:"",depth:20},
        tuples:[{entity:{type:"organization",id:$t},
                 relation:$rel,
                 subject:{type:"user",id:$u}}]}' \
      | curl -sf -X POST "$PERMIFY_URL/v1/tenants/$t/data/relationships/write" \
          -H 'Content-Type: application/json' -d @- >/dev/null
  done
done
echo "permify-seed: done"
```

Role churn is event-driven thereafter: staff account create/role-change
handlers call `permify.Client.WriteRelationship` /
`DeleteRelationship` (which also invalidate the decision cache).

## Migration path

1. **Phase 0 — off** (`PERMIFY_URL` unset): `InProcessAuthorizer`,
   middleware is a passthrough, zero behavior change. *Current default.*
2. **Phase 1 — shadow** (`PERMIFY_URL` set, `PERMIFY_MODE` unset or
   `shadow`): decisions computed and divergences logged
   (`member-svc: authz shadow ...`), never enforced. Run ≥2 weeks across
   a payroll cycle; investigate every divergence line before Phase 2.
3. **Phase 2 — enforce** (`PERMIFY_MODE=enforce`): Permify verdicts are
   live per the failure-class policy below. Rollback = unset
   `PERMIFY_MODE` (back to shadow) or `PERMIFY_URL` (back to Phase 0).

## Failure modes

| Failure | Read class | Approve / settle / move-money class |
|---|---|---|
| Permify down/timeout (500ms, `PERMIFY_TIMEOUT`) | fall back to in-process RBAC (`permify-failopen`) | **DENY** — 503 `AUTHZ_UNAVAILABLE` (`permify-failclosed`) |
| Permify denies | 403 `FORBIDDEN` (enforce) / logged (shadow) | 403 `FORBIDDEN` (enforce) / logged (shadow) |
| `PERMIFY_URL` unset | in-process RBAC (current behavior) | in-process RBAC (current behavior) |
| Malformed `PERMIFY_TIMEOUT`/`PERMIFY_CACHE_TTL` | defaults (500ms/30s) + logged warning | same |

Money and approvals NEVER proceed on a policy-plane outage when Permify
is configured — this is the documented ApprovalGate behavior.

## Cache semantics & revocation SLA

- Only **allow** decisions are cached (TTL default 30s,
  `PERMIFY_CACHE_TTL`); denials are never cached, so a fresh grant takes
  effect on the very next check.
- Relationship writes/deletes **invalidate the whole cache immediately**
  (`WriteRelationship`/`DeleteRelationship`), so local revocations are
  instant.
- Worst-case revocation latency for changes made OUTSIDE the client
  (another pod, direct API): ≤ cache TTL (**revocation SLA ≤ 30s**).
  Reduce `PERMIFY_CACHE_TTL` for tighter SLAs at the cost of check QPS.
- Cache keys include tenant, entity, permission, subject, and the ABAC
  context (`is_creator=true` never shares an entry with `false`).

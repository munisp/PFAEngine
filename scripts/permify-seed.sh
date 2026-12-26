#!/usr/bin/env bash
# permify-seed.sh — load schema + seed staff role relationships.
# Idempotent: schema writes create versions; relationship writes are
# upsert-semantics server-side (snap tokens). Env:
#   PERMIFY_URL (default http://localhost:3476)
#   DATABASE_URL (staff source; default compose DSN)
#
# Run it with `sh scripts/permify-seed.sh` — some workspace mounts are
# noexec, so invoking via sh works even when ./scripts/permify-seed.sh
# cannot be exec'd directly.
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

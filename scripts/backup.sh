#!/usr/bin/env bash
# =============================================================================
# PFAEngine — Postgres backup (DR wave 3)
#
# Modes (auto-detected, override with BACKUP_MODE=pg_dump|copy):
#   pg_dump  — preferred. `pg_dump -Fc` custom-format archive: full fidelity
#              (schema, constraints, triggers incl. WORM, functions, data).
#              Restore with pg_restore (see scripts/restore-verify.sh).
#   copy     — FALLBACK for hosts without pg_dump (e.g. minimal pg tarballs
#              that ship only initdb/pg_ctl/postgres). Python + psycopg2
#              emits a gzip'd plain-SQL archive: CREATE TABLE (columns,
#              not-null, defaults, PKs), CREATE SEQUENCE + setval, and COPY
#              data blocks.
#              FIDELITY LIMITS of the fallback (data-only, DR-drill grade):
#                * NO non-PK indexes, FK/unique/check constraints, triggers
#                  (the WORM triggers from 0013 are NOT reproduced), views,
#                  functions, extensions, roles/GRANTs.
#                * After replaying a COPY-mode archive, re-apply
#                  db/migrations/*.sql (or pg_dump --schema-only from a
#                  reference cluster) to restore triggers/indexes/functions.
#              Row counts still match 1:1, so restore-verify.sh validates.
#              Production images MUST ship pg_dump (deploy/backup.Dockerfile
#              is based on postgres:16-alpine, which does).
#
# Env:
#   DATABASE_URL        (required) postgres://... DSN of the SOURCE database.
#   BACKUP_DIR          default /backups — local archive directory.
#   RETENTION_DAYS      default 14 — local archives older than this are pruned.
#   BACKUP_MODE         auto|pg_dump|copy (default auto).
#   STORAGE_SVC_URL     optional — base URL of the OpenDAL storage gateway
#   STORAGE_SVC_TOKEN   optional — bearer token for storage-svc.
#                       When BOTH are set, the archive + sidecars are uploaded
#                       to {STORAGE_SVC_URL}/obj/backups/<file> (PUT, bearer
#                       auth — storage-svc presign is GET-only by design, see
#                       storage-svc/src/presign.rs). When unset, this step is
#                       skipped with a printed note. Upload failure FAILS the
#                       backup (exit non-zero): a local-only copy is not DR.
#
# Artifacts per run (BACKUP_DIR):
#   pfaengine-<UTCts>.dump           (pg_dump mode) or
#   pfaengine-<UTCts>.sql.gz         (copy mode)
#   pfaengine-<UTCts>.manifest.json  (mode, ts, db, pg version, row counts)
#   pfaengine-<UTCts>.<ext>.sha256   (sha256 sidecar, `sha256sum -c` format)
#
# Exit code: 0 on success, non-zero on any failure (suitable for cron alerting
# and k8s CronJob backoff).
# =============================================================================
set -euo pipefail

log() { printf '[backup %s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

DATABASE_URL="${DATABASE_URL:-}"
[ -n "$DATABASE_URL" ] || die "DATABASE_URL is required"
BACKUP_DIR="${BACKUP_DIR:-/backups}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"
BACKUP_MODE="${BACKUP_MODE:-auto}"
STORAGE_SVC_URL="${STORAGE_SVC_URL:-}"
STORAGE_SVC_TOKEN="${STORAGE_SVC_TOKEN:-}"

mkdir -p "$BACKUP_DIR" || die "cannot create BACKUP_DIR=$BACKUP_DIR"

TS="$(date -u +%Y%m%d-%H%M%S)"
BASENAME="pfaengine-$TS"

# ---- mode selection ---------------------------------------------------------
if [ "$BACKUP_MODE" = "auto" ]; then
  if command -v pg_dump >/dev/null 2>&1; then
    BACKUP_MODE="pg_dump"
  elif command -v python3 >/dev/null 2>&1; then
    BACKUP_MODE="copy"
  else
    die "neither pg_dump nor python3 found; cannot run any backup mode"
  fi
fi
log "mode=$BACKUP_MODE dir=$BACKUP_DIR retention=${RETENTION_DAYS}d"

# ---- manifest (row counts captured at backup time; used by restore-verify) --
MANIFEST="$BACKUP_DIR/$BASENAME.manifest.json"
capture_manifest() {
  # Emits {"mode":..,"ts":..,"tables":{"public.t":N,...}} via psql when
  # available, else python/psycopg2. Table list: user tables in all
  # non-system schemas (matches both dump modes).
  if command -v psql >/dev/null 2>&1; then
    local tables t n first=1
    tables="$(psql "$DATABASE_URL" -Atc \
      "SELECT n.nspname||'.'||c.relname FROM pg_class c \
       JOIN pg_namespace n ON n.oid=c.relnamespace \
       WHERE c.relkind='r' AND n.nspname NOT IN ('pg_catalog','information_schema') \
       ORDER BY 1")" || die "manifest: cannot list tables"
    printf '{"mode":"%s","ts":"%s","tables":{' "$BACKUP_MODE" "$TS" >"$MANIFEST"
    for t in $tables; do
      n="$(psql "$DATABASE_URL" -Atc "SELECT count(*) FROM $t")" \
        || die "manifest: count failed for $t"
      [ $first -eq 1 ] || printf ',' >>"$MANIFEST"
      first=0
      printf '"%s":%s' "$t" "$n" >>"$MANIFEST"
    done
    printf '}}' >>"$MANIFEST"
  else
    command -v python3 >/dev/null 2>&1 || die "manifest: need psql or python3"
    BACKUP_MODE="$BACKUP_MODE" TS="$TS" MANIFEST="$MANIFEST" python3 - <<'PY'
import json, os
import psycopg2
conn = psycopg2.connect(os.environ["DATABASE_URL"])
cur = conn.cursor()
cur.execute("""
    SELECT n.nspname || '.' || c.relname
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind = 'r'
      AND n.nspname NOT IN ('pg_catalog', 'information_schema')
    ORDER BY 1
""")
tables = [r[0] for r in cur.fetchall()]
counts = {}
for t in tables:
    cur.execute('SELECT count(*) FROM "%s"."%s"' % tuple(t.split('.', 1)))
    counts[t] = cur.fetchone()[0]
with open(os.environ["MANIFEST"], "w") as f:
    json.dump({"mode": os.environ["BACKUP_MODE"], "ts": os.environ["TS"],
               "tables": counts}, f, sort_keys=True)
PY
  fi
}

# ---- pg_dump mode -----------------------------------------------------------
dump_pg_dump() {
  command -v pg_dump >/dev/null 2>&1 || die "BACKUP_MODE=pg_dump but pg_dump not in PATH"
  ARCHIVE="$BACKUP_DIR/$BASENAME.dump"
  log "pg_dump -Fc -> $ARCHIVE"
  pg_dump --format=custom --file="$ARCHIVE" "$DATABASE_URL" \
    || die "pg_dump failed"
}

# ---- COPY fallback mode -----------------------------------------------------
dump_copy() {
  command -v python3 >/dev/null 2>&1 || die "BACKUP_MODE=copy requires python3"
  ARCHIVE="$BACKUP_DIR/$BASENAME.sql.gz"
  log "python/psycopg2 COPY dump -> $ARCHIVE (fallback fidelity, see header)"
  ARCHIVE="$ARCHIVE" python3 - <<'PY' || die "copy-mode dump failed"
import gzip, os, sys
try:
    import psycopg2
except ImportError:
    sys.exit("psycopg2 not importable (check PYTHONPATH)")
import io

conn = psycopg2.connect(os.environ["DATABASE_URL"])
conn.set_session(autocommit=True)
cur = conn.cursor()

cur.execute("""
    SELECT n.nspname, c.relname FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind = 'r'
      AND n.nspname NOT IN ('pg_catalog', 'information_schema')
    ORDER BY 1, 2
""")
tables = cur.fetchall()

def cols(schema, table):
    cur.execute("""
        SELECT a.attname,
               pg_catalog.format_type(a.atttypid, a.atttypmod),
               a.attnotnull,
               pg_get_expr(d.adbin, d.adrelid)
        FROM pg_attribute a
        LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
        WHERE a.attrelid = %s::regclass AND a.attnum > 0 AND NOT a.attisdropped
        ORDER BY a.attnum
    """, ('"%s"."%s"' % (schema, table),))
    return cur.fetchall()

def pks(schema, table):
    cur.execute("""
        SELECT a.attname FROM pg_index i
        JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
        WHERE i.indrelid = %s::regclass AND i.indisprimary
        ORDER BY array_position(i.indkey, a.attnum)
    """, ('"%s"."%s"' % (schema, table),))
    return [r[0] for r in cur.fetchall()]

out = gzip.open(os.environ["ARCHIVE"], "wt", encoding="utf-8")
out.write("-- PFAEngine COPY-mode backup (fallback fidelity: schema = columns/\n")
out.write("-- defaults/PKs/sequences only; re-apply db/migrations for triggers,\n")
out.write("-- indexes, FKs, functions. See scripts/backup.sh header.\n")
out.write("SET client_encoding = 'UTF8';\n")

# Sequences first so nextval() defaults resolve.
cur.execute("""
    SELECT n.nspname, c.relname FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind = 'S' AND n.nspname NOT IN ('pg_catalog','information_schema')
    ORDER BY 1, 2
""")
seqs = cur.fetchall()
for s, q in seqs:
    cur.execute('SELECT last_value, is_called FROM "%s"."%s"' % (s, q))
    last, called = cur.fetchone()
    out.write('CREATE SEQUENCE IF NOT EXISTS "%s"."%s";\n' % (s, q))
    if called:
        out.write("SELECT pg_catalog.setval('\"%s\".\"%s\"', %d, true);\n" % (s, q, last))

# Non-public schemas (e.g. `analytics`, migration 0016) must exist before
# their tables — CREATE TABLE "schema"."table" does not auto-create them.
for schema in sorted({s for s, _ in tables} - {"public"}):
    out.write('CREATE SCHEMA IF NOT EXISTS "%s";\n' % schema)

for schema, table in tables:
    defs = []
    for name, typ, notnull, default in cols(schema, table):
        d = '"%s" %s' % (name, typ)
        if default is not None:
            d += ' DEFAULT %s' % default
        if notnull:
            d += ' NOT NULL'
        defs.append(d)
    pk = pks(schema, table)
    if pk:
        defs.append('PRIMARY KEY (%s)' % ', '.join('"%s"' % c for c in pk))
    out.write('CREATE TABLE IF NOT EXISTS "%s"."%s" (\n  %s\n);\n'
              % (schema, table, ',\n  '.join(defs)))

for schema, table in tables:
    colnames = [r[0] for r in cols(schema, table)]
    collist = ', '.join('"%s"' % c for c in colnames)
    qualified = '"%s"."%s"' % (schema, table)
    buf = io.StringIO()
    cur.copy_expert('COPY %s (%s) TO STDOUT' % (qualified, collist), buf)
    out.write('COPY "%s"."%s" (%s) FROM stdin;\n' % (schema, table, collist))
    out.write(buf.getvalue())
    out.write('\\.\n')

out.close()
print("copy-mode: %d tables, %d sequences" % (len(tables), len(seqs)), file=sys.stderr)
PY
}

# ---- run --------------------------------------------------------------------
case "$BACKUP_MODE" in
  pg_dump) dump_pg_dump ;;
  copy)    dump_copy ;;
  *)       die "unknown BACKUP_MODE=$BACKUP_MODE (auto|pg_dump|copy)" ;;
esac

capture_manifest
log "manifest: $MANIFEST"

# sha256 sidecar, in `sha256sum -c`-verifiable form (basename, run from dir).
( cd "$BACKUP_DIR" && sha256sum "$(basename "$ARCHIVE")" >"$(basename "$ARCHIVE").sha256" ) \
  || die "checksum failed"
( cd "$BACKUP_DIR" && sha256sum -c "$(basename "$ARCHIVE").sha256" >/dev/null ) \
  || die "checksum self-verify failed"
log "checksum: $ARCHIVE.sha256 (verified)"

# ---- retention prune --------------------------------------------------------
pruned="$(find "$BACKUP_DIR" -maxdepth 1 -type f -name 'pfaengine-*' \
  -mtime +"$RETENTION_DAYS" -print -delete | wc -l)"
[ "$pruned" = "0" ] || log "retention: pruned $pruned file(s) older than ${RETENTION_DAYS}d"

# ---- optional object-storage upload via storage-svc (OpenDAL gateway) -------
if [ -n "$STORAGE_SVC_URL" ] && [ -n "$STORAGE_SVC_TOKEN" ]; then
  base="${STORAGE_SVC_URL%/}"
  for f in "$ARCHIVE" "$ARCHIVE.sha256" "$MANIFEST"; do
    key="backups/$(basename "$f")"
    curl -fsS -X PUT -H "Authorization: Bearer $STORAGE_SVC_TOKEN" \
      --data-binary "@$f" "$base/obj/$key" >/dev/null \
      || die "storage-svc upload failed for $key"
    log "uploaded: $base/obj/$key"
  done
else
  log "note: STORAGE_SVC_URL/STORAGE_SVC_TOKEN unset — skipping object-storage upload (local archive only)"
fi

SIZE="$(stat -c%s "$ARCHIVE" 2>/dev/null || wc -c <"$ARCHIVE")"
# Final stdout line: archive path + size (consumed by cron logs / alerting).
echo "BACKUP OK: $ARCHIVE (${SIZE} bytes)"

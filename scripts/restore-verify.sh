#!/usr/bin/env bash
# =============================================================================
# PFAEngine — restore + verify (DR wave 3)
#
# Restores an archive produced by scripts/backup.sh into a TARGET database
# (ideally a scratch cluster — see docs/DR.md for the quarterly drill
# procedure) and verifies row counts against the manifest captured at backup
# time. Prints PASS/FAIL per table; exit code 0 only when every table matches.
#
# Usage:
#   scripts/restore-verify.sh <archive> <target-DATABASE_URL>
#   scripts/restore-verify.sh <archive>          # target from TARGET_DATABASE_URL
#
# Archive kinds:
#   *.dump    pg_dump custom format  -> pg_restore --clean --if-exists
#   *.sql.gz  COPY-mode fallback     -> psql replay (or python/psycopg2 replay
#                                       when psql is absent)
#
# Sidecars (auto-located next to the archive):
#   <base>.sha256         verified with `sha256sum -c` when present (a missing
#                         sidecar is a WARNING, not a failure — the drill
#                         should still proceed for very old archives)
#   <base>.manifest.json  table row counts captured at backup time
#
# Notes:
#   - The target database must already exist (createdb). For a full-fidelity
#     drill, restore into a freshly initdb'd cluster.
#   - COPY-mode archives intentionally lack triggers/indexes/FKs (see
#     backup.sh header); re-apply db/migrations/*.sql afterwards if the
#     restored cluster will serve traffic.
#   - WORM triggers (0013) do not interfere: restore is INSERT-only.
# =============================================================================
set -euo pipefail

log() { printf '[restore-verify %s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 2; }

ARCHIVE="${1:-}"
TARGET="${2:-${TARGET_DATABASE_URL:-}}"
[ -n "$ARCHIVE" ] || die "usage: restore-verify.sh <archive> <target-DATABASE_URL>"
[ -n "$TARGET" ] || die "target DATABASE_URL required (arg 2 or TARGET_DATABASE_URL)"
[ -f "$ARCHIVE" ] || die "archive not found: $ARCHIVE"

dir="$(cd "$(dirname "$ARCHIVE")" && pwd)"
base="$(basename "$ARCHIVE")"
stem="${base%.dump}"; stem="${stem%.sql.gz}"; stem="${stem%.sql}"
MANIFEST="$dir/$stem.manifest.json"
SHA="$dir/$base.sha256"

# ---- 1. checksum ------------------------------------------------------------
if [ -f "$SHA" ]; then
  ( cd "$dir" && sha256sum -c "$base.sha256" >/dev/null ) \
    || die "sha256 mismatch — archive corrupt: $ARCHIVE"
  log "checksum OK ($base.sha256)"
else
  log "WARNING: no sha256 sidecar at $SHA — skipping integrity check"
fi

# ---- 2. restore -------------------------------------------------------------
log "restoring $base -> target database"
case "$base" in
  *.dump)
    command -v pg_restore >/dev/null 2>&1 || die "pg_restore required for .dump archives"
    # --clean --if-exists: idempotent re-runs into the same scratch DB.
    pg_restore --clean --if-exists --no-owner --no-privileges \
      --exit-on-error -d "$TARGET" "$ARCHIVE" \
      || die "pg_restore failed"
    ;;
  *.sql.gz|*.sql)
    if command -v psql >/dev/null 2>&1; then
      if [[ "$base" == *.gz ]]; then
        zcat "$ARCHIVE" | psql "$TARGET" -v ON_ERROR_STOP=1 -q \
          || die "psql replay failed"
      else
        psql "$TARGET" -v ON_ERROR_STOP=1 -q -f "$ARCHIVE" \
          || die "psql replay failed"
      fi
    else
      # psql absent: python replay. backup.sh writes one statement per line
      # (DDL terminated by ';') and well-delimited COPY ... FROM stdin blocks,
      # so a line-oriented replay is exact.
      command -v python3 >/dev/null 2>&1 || die "need psql or python3 to replay $base"
      ARCHIVE="$ARCHIVE" TARGET="$TARGET" python3 - <<'PY' || die "python replay failed"
import gzip, io, os, sys
import psycopg2

path = os.environ["ARCHIVE"]
opener = gzip.open if path.endswith(".gz") else open
conn = psycopg2.connect(os.environ["TARGET"])
conn.set_session(autocommit=True)
cur = conn.cursor()
with opener(path, "rt", encoding="utf-8") as f:
    stmt = ""
    for line in f:
        if stmt == "" and line.startswith("COPY ") and line.rstrip().endswith("FROM stdin;"):
            buf = io.StringIO()
            for dline in f:
                if dline.rstrip("\n") == "\\.":
                    break
                buf.write(dline)
            buf.seek(0)  # copy_expert reads from the buffer position
            cur.copy_expert(line.strip(), buf)
            continue
        if stmt == "" and (line.startswith("--") or not line.strip()):
            continue
        stmt += line
        if line.rstrip().endswith(";"):
            cur.execute(stmt)
            stmt = ""
    if stmt.strip():
        cur.execute(stmt)
print("python replay complete", file=sys.stderr)
PY
    fi
    ;;
  *)
    die "unrecognised archive extension (want .dump / .sql.gz / .sql): $base"
    ;;
esac
log "restore complete"

# ---- 3. verify row counts against the manifest ------------------------------
[ -f "$MANIFEST" ] || die "manifest not found: $MANIFEST (cannot verify)"

# Emit "table count" lines from the manifest JSON.
if command -v python3 >/dev/null 2>&1; then
  PAIRS="$(MANIFEST="$MANIFEST" python3 - <<'PY'
import json, os
with open(os.environ["MANIFEST"]) as f:
    m = json.load(f)
for t, n in sorted(m.get("tables", {}).items()):
    print(t, n)
PY
)"
else
  # Fallback parser for the flat JSON backup.sh writes ({"a.b":12,...}).
  PAIRS="$(sed -e 's/.*"tables":{//' -e 's/}}.*$//' "$MANIFEST" \
    | tr ',' '\n' | sed -E 's/^"([^"]+)":([0-9]+)$/\1 \2/' | grep -E '^[a-z_]+\.[a-z_0-9]+ [0-9]+$')"
fi
[ -n "$PAIRS" ] || die "manifest contains no table counts"

if command -v psql >/dev/null 2>&1; then
  fails=0
  while read -r table expected; do
    [ -n "$table" ] || continue
    actual="$(psql "$TARGET" -Atc "SELECT count(*) FROM $table" 2>/dev/null)" \
      || actual="<query failed>"
    if [ "$actual" = "$expected" ]; then
      echo "PASS $table (rows=$actual)"
    else
      echo "FAIL $table (expected=$expected actual=$actual)"
      fails=$((fails + 1))
    fi
  done <<EOF
$PAIRS
EOF
else
  # No psql: single python pass over the manifest.
  rc=0
  TARGET="$TARGET" PAIRS="$PAIRS" python3 - <<'PY'
import os, sys
import psycopg2
conn = psycopg2.connect(os.environ["TARGET"])
cur = conn.cursor()
fails = 0
for line in os.environ["PAIRS"].splitlines():
    if not line.strip():
        continue
    table, expected = line.split()
    schema, t = table.split(".", 1)
    try:
        cur.execute('SELECT count(*) FROM "%s"."%s"' % (schema, t))
        actual = str(cur.fetchone()[0])
    except Exception as e:
        conn.rollback()
        actual = "<query failed: %s>" % e
    if actual == expected:
        print("PASS %s (rows=%s)" % (table, actual))
    else:
        print("FAIL %s (expected=%s actual=%s)" % (table, expected, actual))
        fails += 1
sys.exit(10 + fails if fails else 0)
PY
  rc=$?
  [ $rc -ge 10 ] && fails=$((rc - 10)) || fails=$rc
fi

total="$(printf '%s\n' "$PAIRS" | grep -c .)"
if [ "$fails" -eq 0 ]; then
  echo "RESTORE VERIFY: PASS ($total/$total tables match manifest)"
  exit 0
fi
echo "RESTORE VERIFY: FAIL ($fails of $total tables mismatch)" >&2
exit 1

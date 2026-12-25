#!/usr/bin/env bash
# =============================================================================
# PFAEngine — TigerBeetle-era ledger backup (Wave 16 Track C)
#
# Companion to scripts/backup.sh (the Postgres system-of-record dump —
# that flow already covers the ledger tables ledger_entry/ledger_posting/
# ledger_account: it dumps every user table in the database). This script
# adds the two TigerBeetle-adoption artifacts:
#
#   journal-export  CANONICAL REPLAY PAYLOAD. Exports the Postgres ledger
#                   journal (ledger_entry JOIN ledger_posting, durable
#                   replay order (tenant_id, seq) per migration 0017) as
#                   gzipped JSONL — one JSON object per journal entry with
#                   its postings. This is THE restore/replay source for
#                   BOTH stores:
#                     * replay into a fresh Postgres (rebuild the journal,
#                       then boot-rehydrate the engines), and
#                     * replay into a fresh TigerBeetle cluster (re-post
#                       every transfer in seq order) —
#                   see docs/LEDGER-BACKUP.md. A data-file snapshot only
#                   restores a TB replica to "some" point in time; the
#                   journal dump is the deterministic, auditable replay
#                   source the AC-05 ledger-replay-parity gate verifies.
#   tb-snapshot     TigerBeetle data-file snapshot, per replica. The
#                   3-node replication cluster is the PRIMARY TB backup
#                   (any single replica loss is re-replicated from the
#                   quorum); the file snapshot is the cold/off-box copy.
#                   DEFAULT MODE copies files from a QUIESCED replica
#                   (stop the replica process or take a filesystem/
#                   volume snapshot first — copying a live data file can
#                   tear a superblock write). Set TB_LIVE_COPY_ACK=yes to
#                   override (crash-consistent only; TB recovers from a
#                   torn file on next start, so this is safe but the
#                   snapshot is not point-in-time).
#   all             journal-export, then tb-snapshot when TB_DATA_FILES
#                   is set (skipped with a printed note otherwise).
#
# Env:
#   DATABASE_URL        (journal-export) postgres://... DSN of the SOURCE.
#   TB_DATA_FILES       (tb-snapshot) space-separated TigerBeetle data
#                       file paths, one per replica (e.g.
#                       "/var/lib/tb0/0_0.tigerbeetle /var/lib/tb1/0_1.tigerbeetle").
#   TB_LIVE_COPY_ACK    yes = allow copying possibly-live data files
#                       (crash-consistent; see above). Default: refuse.
#   BACKUP_DIR          default /backups — local archive directory.
#   RETENTION_DAYS      default 14 — local archives older than this are pruned.
#   STORAGE_SVC_URL     optional — storage-svc (OpenDAL) base URL.
#   STORAGE_SVC_TOKEN   optional — bearer token. When BOTH are set, the
#                       artifacts + sidecars upload to
#                       {STORAGE_SVC_URL}/obj/backups/<file> (same
#                       convention as scripts/backup.sh). Upload failure
#                       FAILS the run: a local-only copy is not DR.
#
# Artifacts (BACKUP_DIR):
#   pfaengine-journal-<UTCts>.jsonl.gz       journal-export payload
#   pfaengine-journal-<UTCts>.manifest.json  {mode, ts, entries, sha256}
#   tb-replica<N>-<UTCts>.tigerbeetle        per-replica data-file copy
#   tb-replica<N>-<UTCts>.manifest.json      {mode, ts, source, bytes, sha256}
#   *.sha256                                  sha256sum -c sidecars
#
# Exit code: 0 on success, non-zero on any failure (cron alerting / k8s
# CronJob backoff).
# =============================================================================
set -euo pipefail

log() { printf '[backup-tb %s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

BACKUP_DIR="${BACKUP_DIR:-/backups}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"
STORAGE_SVC_URL="${STORAGE_SVC_URL:-}"
STORAGE_SVC_TOKEN="${STORAGE_SVC_TOKEN:-}"
TB_DATA_FILES="${TB_DATA_FILES:-}"
TB_LIVE_COPY_ACK="${TB_LIVE_COPY_ACK:-no}"

TS="$(date -u +%Y%m%d-%H%M%S)"

mkdir -p "$BACKUP_DIR" || die "cannot create BACKUP_DIR=$BACKUP_DIR"

# sha256 sidecar in `sha256sum -c` form + self-verify (backup.sh convention).
write_checksum() {
  ( cd "$BACKUP_DIR" && sha256sum "$(basename "$1")" >"$(basename "$1").sha256" ) \
    || die "checksum failed for $1"
  ( cd "$BACKUP_DIR" && sha256sum -c "$(basename "$1").sha256" >/dev/null ) \
    || die "checksum self-verify failed for $1"
}

# Optional object-storage upload (storage-svc presign is GET-only; PUT with
# bearer auth, same key convention as scripts/backup.sh).
upload_artifacts() {
  if [ -n "$STORAGE_SVC_URL" ] && [ -n "$STORAGE_SVC_TOKEN" ]; then
    local base f key
    base="${STORAGE_SVC_URL%/}"
    for f in "$@"; do
      key="backups/$(basename "$f")"
      curl -fsS -X PUT -H "Authorization: Bearer $STORAGE_SVC_TOKEN" \
        --data-binary "@$f" "$base/obj/$key" >/dev/null \
        || die "storage-svc upload failed for $key"
      log "uploaded: $base/obj/$key"
    done
  else
    log "note: STORAGE_SVC_URL/STORAGE_SVC_TOKEN unset — skipping object-storage upload (local archive only)"
  fi
}

# ---- journal-export ---------------------------------------------------------
journal_export() {
  local DATABASE_URL="${DATABASE_URL:-}"
  [ -n "$DATABASE_URL" ] || die "journal-export requires DATABASE_URL"
  command -v psql >/dev/null 2>&1 || die "journal-export requires psql"

  local archive="$BACKUP_DIR/pfaengine-journal-$TS.jsonl.gz"
  local manifest="$BACKUP_DIR/pfaengine-journal-$TS.manifest.json"
  log "journal-export: ledger_entry+ledger_posting (replay order seq) -> $archive"

  # One JSON object per journal entry, durable replay order (0017: seq),
  # postings nested ordered by account_id. \pset footer off keeps the
  # output pure JSONL.
  psql "$DATABASE_URL" -At --no-psqlrc -c \
    "SELECT row_to_json(j) FROM (
       SELECT e.seq, e.id, e.tenant_id, e.memo, e.reference, e.reversal_of,
              e.posted_at,
              (SELECT json_agg(json_build_object(
                         'account_id', p.account_id,
                         'debit_kobo', p.debit_kobo,
                         'credit_kobo', p.credit_kobo)
                       ORDER BY p.account_id)
                 FROM ledger_posting p WHERE p.entry_id = e.id) AS postings
       FROM ledger_entry e ORDER BY e.seq
     ) j" | gzip -1 >"$archive" || die "journal-export query failed"

  local entries
  entries="$(psql "$DATABASE_URL" -At --no-psqlrc -c 'SELECT count(*) FROM ledger_entry')" \
    || die "journal-export entry count failed"
  printf '{"mode":"journal-export","ts":"%s","entries":%s}\n' "$TS" "$entries" >"$manifest"
  write_checksum "$archive"
  upload_artifacts "$archive" "$archive.sha256" "$manifest"
  local size
  size="$(stat -c%s "$archive" 2>/dev/null || wc -c <"$archive")"
  echo "BACKUP OK: $archive (${size} bytes, $entries entries)"
}

# ---- tb-snapshot ------------------------------------------------------------
tb_snapshot() {
  [ -n "$TB_DATA_FILES" ] || die "tb-snapshot requires TB_DATA_FILES (space-separated data file paths)"
  if [ "$TB_LIVE_COPY_ACK" != "yes" ]; then
    log "tb-snapshot: refusing to copy without TB_LIVE_COPY_ACK=yes — quiesce"
    log "  the replica (stop the tigerbeetle process or take a filesystem/volume"
    log "  snapshot) first, or acknowledge crash-consistent live copy explicitly."
    die "TB_LIVE_COPY_ACK not set (see script header)"
  fi

  local i=0 f base manifest bytes src_bytes
  for f in $TB_DATA_FILES; do
    [ -f "$f" ] || die "TB data file not found: $f"
    base="tb-replica$i-$TS.tigerbeetle"
    manifest="$BACKUP_DIR/tb-replica$i-$TS.manifest.json"
    log "tb-snapshot: replica $i: $f -> $BACKUP_DIR/$base"
    # reflink when the fs supports it (instant, CoW); plain copy otherwise.
    cp --reflink=auto -- "$f" "$BACKUP_DIR/$base" || die "copy failed for $f"
    src_bytes="$(stat -c%s "$f")"
    bytes="$(stat -c%s "$BACKUP_DIR/$base")"
    [ "$bytes" = "$src_bytes" ] || die "size mismatch after copy: $f ($src_bytes != $bytes)"
    printf '{"mode":"tb-snapshot","ts":"%s","replica":%d,"source":"%s","bytes":%s}\n' \
      "$TS" "$i" "$f" "$bytes" >"$manifest"
    write_checksum "$BACKUP_DIR/$base"
    upload_artifacts "$BACKUP_DIR/$base" "$BACKUP_DIR/$base.sha256" "$manifest"
    echo "BACKUP OK: $BACKUP_DIR/$base (${bytes} bytes)"
    i=$((i + 1))
  done
  [ "$i" -gt 0 ] || die "TB_DATA_FILES was set but empty"
}

# ---- retention prune (shared pfaengine/tb artifact prefixes) ----------------
prune() {
  local pruned
  pruned="$(find "$BACKUP_DIR" -maxdepth 1 -type f \
    \( -name 'pfaengine-journal-*' -o -name 'tb-replica*' \) \
    -mtime +"$RETENTION_DAYS" -print -delete | wc -l)"
  [ "$pruned" = "0" ] || log "retention: pruned $pruned file(s) older than ${RETENTION_DAYS}d"
}

CMD="${1:-all}"
case "$CMD" in
  journal-export) journal_export ;;
  tb-snapshot)    tb_snapshot ;;
  all)
    journal_export
    if [ -n "$TB_DATA_FILES" ]; then
      tb_snapshot
    else
      log "note: TB_DATA_FILES unset — skipping tb-snapshot (journal-export only)"
    fi
    ;;
  *) die "usage: backup-tb.sh [journal-export|tb-snapshot|all]" ;;
esac
prune

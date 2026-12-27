"""pgcdc — docker-less logical-decoding CDC source adapter for the bronze
lake, using Postgres's built-in `test_decoding` plugin (no Debezium, no
Kafka). Docs: docs/CDC.md (Wave 29 live proof).

This is a SOURCE ADAPTER only: it produces the same internal
(table, op, row, lsn, source_ts) event dicts the Debezium consumer
produces and feeds them into the SAME apply/compaction machinery
(cdc_consumer.CDCApplier.handle_event), so the bronze layout, watermark
format, incremental model selection, and failure semantics are identical
regardless of which adapter fed the lake.

Durability contract — peek-then-commit:
    1. `pg_logical_slot_peek_changes` reads a batch WITHOUT consuming it
       (the slot's confirmed_flush_lsn does not move).
    2. The batch is applied and FLUSHED to bronze parquet + the CDC
       watermark (durable, atomic-rename writes).
    3. ONLY THEN is the slot advanced past the flushed LSN via
       `pg_logical_slot_get_changes` (the consuming call).

    Crash window: if the process dies between (2) and (3), the next run
    re-peeks the same window and replays it. That is safe because the
    apply is idempotent (upsert/delete by primary key on a compacted
    current-state partition — docs/CDC.md), so replay converges to the
    same bronze state. The reverse order (advance first, flush second)
    would lose the window on crash; peek-then-commit trades exactly that
    loss for a bounded, convergent replay. `--no-slot-advance` exists to
    demonstrate this window in tests and live runs.

test_decoding specifics:
    - Emits one text row per WAL change:
      `table public.X: INSERT|UPDATE|DELETE: col[type]:val ...`
      (UPDATE prints `old-key: ... new-tuple: ...`; TRUNCATE prints no
      row images and is surfaced as a loud warning — run a full refresh).
    - test_decoding does NOT honour publications (it decodes every
      table); this adapter filters changes to the tables listed in the
      pfaengine_pub publication, queried live from pg_publication_tables.
    - REPLICA IDENTITY FULL (migration 0011) makes DELETE/UPDATE lines
      carry the full old row, so deletes always include the primary key.
    - The slot is persistent: restart resumes at confirmed_flush_lsn
      with zero loss (WAL is pinned by the slot — monitor its retained
      bytes like any logical slot).

Usage:
    python3 analytics/pgcdc.py --dsn postgres://... --lake ./lake --once
    python3 analytics/pgcdc.py --dsn postgres://... --lake ./lake   # follow
"""
from __future__ import annotations

import argparse
import logging
import os
import re
import signal
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

import cdc_consumer as cdc
import lakeio

log = logging.getLogger("analytics.pgcdc")

HERE = Path(__file__).resolve().parent
DEFAULT_MIGRATIONS = HERE.parent / "db" / "migrations"

DEFAULT_SLOT = "pgcdc_slot"
DEFAULT_PUBLICATION = "pfaengine_pub"

# table public.<name>: INSERT|UPDATE|DELETE|TRUNCATE[: ...]
_CHANGE_RE = re.compile(
    r"^table\s+(?P<schema>[a-z_][a-z0-9_]*)\.(?P<table>[a-z_][a-z0-9_]*)"
    r":\s+(?P<op>INSERT|UPDATE|DELETE|TRUNCATE)(?::\s*(?P<rest>.*))?$",
    re.DOTALL)
# COMMIT 1049 (at 2026-12-27 07:30:04.98257+08) — timestamp present with
# the include-timestamp option.
_COMMIT_RE = re.compile(r"^COMMIT\s+\d+(?:\s+\(at\s+(?P<ts>.+?)\s*\))?$")
_BEGIN_RE = re.compile(r"^BEGIN\b")
# col_name[type name]:<value> — the type may itself contain spaces
# ("timestamp with time zone") but never a closing bracket.
_COL_RE = re.compile(r"([A-Za-z_][A-Za-z0-9_]*)\[([^\]]+)\]:")

_INT_TYPES = {"smallint", "integer", "bigint", "oid"}


def lsn_to_int(lsn: str) -> int:
    """'0/1C5C640' -> 29680576. Used as a monotonically increasing
    offset in the watermark (mirrors the Kafka offset role)."""
    hi, lo = str(lsn).split("/")
    return (int(hi, 16) << 32) | int(lo, 16)


def _parse_value(text: str, i: int, typ: str):
    """Parse one test_decoding value starting at index i: a 'quoted'
    string ('' escapes a quote), bare null, or a bare token (numbers,
    booleans). Returns (python_value, next_index)."""
    if text.startswith("null", i) and (i + 4 == len(text)
                                       or text[i + 4] == " "):
        return None, i + 4
    if i < len(text) and text[i] == "'":
        buf: list[str] = []
        j = i + 1
        while j < len(text):
            ch = text[j]
            if ch == "'":
                if j + 1 < len(text) and text[j + 1] == "'":
                    buf.append("'")
                    j += 2
                    continue
                j += 1
                break
            buf.append(ch)
            j += 1
        return "".join(buf), j
    m = re.match(r"[^\s]+", text[i:])
    if not m:
        return None, i
    tok = m.group(0)
    if typ in _INT_TYPES:
        try:
            return int(tok), i + m.end()
        except ValueError:
            return tok, i + m.end()
    if typ == "boolean":
        return tok == "true", i + m.end()
    return tok, i + m.end()


def _parse_columns(text: str) -> dict:
    """Parse the `col[type]:value col2[type2]:value2 ...` tail into a
    row dict. ints/booleans are typed; everything else stays a string
    (cdc_consumer._coerce_value coerces to the existing bronze column
    types at apply time)."""
    cols: dict = {}
    i = 0
    n = len(text)
    while i < n:
        m = _COL_RE.match(text, i)
        if not m:
            break
        name, typ = m.group(1), m.group(2)
        val, i = _parse_value(text, m.end(), typ)
        cols[name] = val
        if i < n and text[i] == " ":
            i += 1
    return cols


def parse_change(data: str) -> dict | None:
    """Parse one test_decoding text row into the shared event dict
    {"table", "op", "row"} or None for transaction-control lines
    (BEGIN/COMMIT/etc.).

    op is one of "c" (INSERT), "u" (UPDATE — the new tuple), "d"
    (DELETE — the old row, full thanks to REPLICA IDENTITY FULL).
    TRUNCATE returns {"op": "truncate", ...} so the caller can warn;
    it carries no row images."""
    m = _CHANGE_RE.match(data.strip())
    if not m:
        return None
    table, op, rest = m.group("table"), m.group("op"), m.group("rest") or ""
    if op == "TRUNCATE":
        return {"table": table, "op": "truncate", "row": {}}
    if op == "UPDATE" and rest.startswith("old-key:"):
        # REPLICA IDENTITY FULL: `old-key: <full old row> new-tuple: <new>`
        idx = rest.find(" new-tuple: ")
        if idx == -1:  # pragma: no cover - defensive, format guaranteed
            return None
        rest = rest[idx + len(" new-tuple: "):]
    kind = {"INSERT": "c", "UPDATE": "u", "DELETE": "d"}[op]
    return {"table": table, "op": kind, "row": _parse_columns(rest)}


def debezium_equivalent(change: dict, lsn: str,
                        source_ts: str | None) -> dict:
    """Shape a parsed test_decoding change into the SAME internal event
    dict the Debezium adapter yields from Kafka JSON:
    {"table", "op", "row", "lsn", "source_ts"} (op c/u/d; the Debezium
    snapshot op "r" has no equivalent here — pgcdc seeds from the bronze
    extract partitions instead)."""
    return {"table": change["table"], "op": change["op"],
            "row": change["row"], "lsn": lsn, "source_ts": source_ts}


class PGLogicalSource:
    """psycopg2 wrapper around the SQL-level logical decoding functions.

    A plain (autocommit) connection is enough — the SQL interface does
    not need the walsender protocol, which keeps this adapter stdlib +
    psycopg2 only. Slot creation is idempotent; the publication table
    list is re-read at startup (test_decoding ignores publications, so
    filtering is the adapter's job)."""

    def __init__(self, dsn: str, slot: str = DEFAULT_SLOT,
                 publication: str = DEFAULT_PUBLICATION):
        import psycopg2
        self.slot = slot
        self.conn = psycopg2.connect(dsn)
        self.conn.autocommit = True
        with self.conn.cursor() as cur:
            cur.execute("SELECT 1 FROM pg_replication_slots"
                        " WHERE slot_name = %s", (slot,))
            if cur.fetchone() is None:
                cur.execute(
                    "SELECT pg_create_logical_replication_slot(%s,"
                    " 'test_decoding')", (slot,))
                log.info("created logical replication slot %r"
                         " (test_decoding)", slot)
            cur.execute(
                "SELECT tablename FROM pg_publication_tables"
                " WHERE pubname = %s AND schemaname = 'public'",
                (publication,))
            tables = {r[0] for r in cur.fetchall()}
        if not tables:
            raise RuntimeError(
                f"publication {publication!r} has no public tables — "
                "run db/migrations/0011_cdc.sql first")
        self.tables = tables
        log.info("slot=%r publication=%r tables=%s", slot, publication,
                 sorted(tables))

    def peek(self, n: int) -> list[tuple[str, int, str]]:
        """Peek up to n changes WITHOUT consuming them (the slot's
        confirmed_flush_lsn does not move). Returns (lsn, xid, data)."""
        with self.conn.cursor() as cur:
            cur.execute(
                "SELECT lsn::text, xid, data"
                " FROM pg_logical_slot_peek_changes(%s, NULL, %s,"
                " 'include-timestamp', '1')", (self.slot, n))
            return [(str(lsn), int(xid), data)
                    for lsn, xid, data in cur.fetchall()]

    def advance(self, upto_lsn: str) -> None:
        """Consume (discard) all changes up to `upto_lsn`, advancing the
        slot. Called ONLY after the peeked batch is durably flushed to
        bronze — the peek-then-commit contract (module docstring)."""
        with self.conn.cursor() as cur:
            cur.execute(
                "SELECT count(*) FROM pg_logical_slot_get_changes"
                "(%s, %s, NULL)", (self.slot, upto_lsn))

    def confirmed_flush_lsn(self) -> str | None:
        with self.conn.cursor() as cur:
            cur.execute("SELECT confirmed_flush_lsn::text"
                        " FROM pg_replication_slots WHERE slot_name = %s",
                        (self.slot,))
            row = cur.fetchone()
        return row[0] if row else None

    def close(self) -> None:
        self.conn.close()


def _commit_index(changes: list[tuple[str, int, str]]) -> int:
    """Index of the LAST COMMIT line in a peeked batch, or -1.

    The slot may only be advanced past a COMMIT: consuming a prefix that
    ends mid-transaction would permanently drop that transaction's
    remaining rows (get_changes never re-emits them)."""
    idx = -1
    for i, (_lsn, _xid, data) in enumerate(changes):
        if _COMMIT_RE.match(data):
            idx = i
    return idx


def clip_window(changes: list[tuple[str, int, str]],
                max_bytes: int = 0) -> list[tuple[str, int, str]]:
    """Clip a peeked batch to a complete-transaction prefix.

    Two invariants, both required by the peek-then-commit contract:
      * never advance the slot past an incomplete transaction — the
        returned prefix ends at (or before) the last COMMIT line;
      * when max_bytes > 0, the decoded payload of the prefix stays
        under max_bytes unless the FIRST transaction alone exceeds it
        (then that one transaction is returned whole — overshoot is the
        price of guaranteed forward progress).
    Rows beyond the prefix are simply not consumed; the next peek
    re-reads them from the slot.
    """
    end = _commit_index(changes)
    if end == -1:
        return []  # no complete transaction in the window
    changes = changes[:end + 1]
    if not max_bytes or max_bytes <= 0:
        return changes
    total = 0
    cut = 0
    for i, (_lsn, _xid, data) in enumerate(changes):
        total += len(data.encode("utf-8", "replace")) \
            if isinstance(data, str) else len(data)
        if _COMMIT_RE.match(data):
            if total > max_bytes and cut:
                return changes[:cut]
            cut = i + 1  # first txn may overshoot: progress guarantee
    return changes[:cut]


def run_pgcdc(dsn: str, lake: str | Path,
              migrations_dir: str | Path = DEFAULT_MIGRATIONS,
              watermark_path: str | Path | None = None,
              slot: str = DEFAULT_SLOT,
              publication: str = DEFAULT_PUBLICATION,
              batch_size: int = 500, poll_seconds: float = 1.0,
              once: bool = False, max_batches: int = 0,
              no_slot_advance: bool = False,
              source: "PGLogicalSource | None" = None,
              max_batch_bytes: int = 0,
              max_poll_seconds: float | None = None,
              idle_backoff: float = 2.0) -> int:
    """Peek -> apply -> flush -> advance loop.

    once: stop when a peek returns fewer than batch_size rows (caught up).
    max_batches: stop after N peek iterations (0 = unbounded); bounded
    mode for live runs / CI. no_slot_advance simulates a crash between
    bronze flush and slot advance (the next run replays the window).

    Micro-batching (docs/CDC.md): each poll peeks up to `batch_size`
    rows, then clips the window to a complete-transaction prefix, bounded
    by `max_batch_bytes` of decoded payload (0 = unbounded) — the slot is
    NEVER advanced past an unflushed or uncommitted transaction. When a
    single transaction straddles the whole peek window (more rows than
    batch_size), the peek limit is grown (x2, up to 64x) until the
    transaction's COMMIT is visible, so giant transactions cannot stall
    or be split by the advance. Idle polls back off exponentially from
    poll_seconds by `idle_backoff` up to `max_poll_seconds`
    (default 10*poll_seconds); any non-empty peek resets the backoff."""
    pk_map = cdc.parse_primary_keys(migrations_dir)
    wm_override = watermark_path or os.environ.get("CDC_WATERMARK_PATH", "")
    if wm_override:
        wm = cdc.Watermark(wm_override)
    else:
        wm = cdc.Watermark("bronze/cdc_watermark.json", lakeio.open_lake(lake))
    applier = cdc.CDCApplier(lake, pk_map, watermark=wm,
                             batch_size=batch_size,
                             flush_seconds=poll_seconds)
    src = source or PGLogicalSource(dsn, slot=slot, publication=publication)

    stop = {"flag": False}

    def _sig(signum, _frame):
        log.info("signal %d — flushing and shutting down", signum)
        stop["flag"] = True

    signal.signal(signal.SIGINT, _sig)
    signal.signal(signal.SIGTERM, _sig)

    if max_poll_seconds is None:
        max_poll_seconds = max(poll_seconds, poll_seconds * 10)
    source_ns = f"pgcdc/{src.slot}"
    truncated: set[str] = set()
    batches = 0
    peek_limit = batch_size  # grows when a txn straddles the window
    idle_sleep = poll_seconds
    log.info("pgcdc following slot=%r lake=%s batch=%d max_bytes=%s "
             "poll=%gs backoff=x%g<=%gs%s",
             src.slot, lake, batch_size,
             max_batch_bytes or "inf", poll_seconds, idle_backoff,
             max_poll_seconds, " (once)" if once else "")
    try:
        while not stop["flag"]:
            # Peek a window that ENDS on a transaction boundary. A giant
            # transaction (> peek_limit rows) would otherwise be cut
            # mid-txn; advancing there would drop its tail. Peeking is
            # non-consuming, so re-peek with a doubled limit until the
            # trailing COMMIT is visible (peek is idempotent).
            changes = src.peek(peek_limit)
            while (len(changes) == peek_limit
                   and not _COMMIT_RE.match(changes[-1][2])):
                peek_limit *= 2
                log.log(logging.WARNING if peek_limit > batch_size * 64
                        else logging.INFO,
                        "transaction straddles peek window — growing "
                        "peek limit to %d (a single committed txn exceeds "
                        "the window; it must be consumed whole)",
                        peek_limit)
                changes = src.peek(peek_limit)
            batches += 1
            # Clip to complete txns within the byte budget; the tail is
            # left unconsumed and re-peeked next iteration.
            peeked_len = len(changes)
            window = clip_window(changes, max_batch_bytes)
            if window and len(window) < peeked_len:
                log.info("micro-batch: %d/%d peeked rows this flush "
                         "(byte budget / txn boundary)",
                         len(window), peeked_len)
            # Caught up = the peek was short (slot had nothing more) and
            # the whole window fit in this flush.
            drained = len(window) == peeked_len and peeked_len < peek_limit
            if drained:
                peek_limit = batch_size  # window drained: reset growth
            changes = window
            last_lsn = None
            commit_ts = None
            for lsn, _xid, data in changes:
                cm = _COMMIT_RE.match(data)
                if cm:
                    commit_ts = cm.group("ts")  # txn commit timestamp
                ev = parse_change(data)
                if ev is not None:
                    if ev["op"] == "truncate":
                        if ev["table"] not in truncated:
                            truncated.add(ev["table"])
                            log.warning(
                                "TRUNCATE on %s: row images unavailable —"
                                " run analytics/run.py full refresh to"
                                " re-sync this table", ev["table"])
                    elif ev["table"] in src.tables:
                        ev = debezium_equivalent(ev, lsn, commit_ts)
                        applier.handle_event(
                            ev["table"],
                            "delete" if ev["op"] == "d" else "upsert",
                            ev["row"], source_ns, partition=0,
                            offset=lsn_to_int(lsn), lsn=ev["lsn"])
                last_lsn = lsn
            if last_lsn is not None:
                # Durable flush FIRST (parquet + watermark), THEN advance
                # the slot. Crash in between => convergent replay.
                applied = applier.flush()
                if no_slot_advance:
                    log.warning("--no-slot-advance: leaving slot at %s "
                                "(crash simulation; next run replays)",
                                src.confirmed_flush_lsn())
                else:
                    src.advance(last_lsn)
                if applied:
                    log.info("flushed %s%s", applied,
                             "" if no_slot_advance
                             else f"; slot advanced to {last_lsn}")
            else:
                applier.flush()
            if changes:
                idle_sleep = poll_seconds  # progress: reset backoff
            if (once and drained) or (
                    max_batches and batches >= max_batches):
                break
            if not changes:
                # Idle backoff: sleep longer the longer the slot stays
                # empty (bounded by max_poll_seconds).
                time.sleep(idle_sleep)
                idle_sleep = min(idle_sleep * idle_backoff,
                                 max_poll_seconds)
    finally:
        applier.flush()
        try:
            flush_lsn = src.confirmed_flush_lsn()
        except Exception:  # connection already torn down
            flush_lsn = None
        if source is None:
            src.close()
    log.info("pgcdc stopped (seq=%d, slot flush=%s)", wm.data["seq"],
             flush_lsn)
    return 0


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(
        description="test_decoding -> bronze parquet CDC source adapter")
    p.add_argument("--dsn", default=os.environ.get("DATABASE_URL", ""))
    p.add_argument("--lake", default=os.environ.get("LAKE_DIR", "./lake"))
    p.add_argument("--migrations", default=str(DEFAULT_MIGRATIONS))
    p.add_argument("--watermark", default=os.environ.get("CDC_WATERMARK_PATH", ""),
                   help="default: <lake>/bronze/cdc_watermark.json")
    p.add_argument("--slot", default=os.environ.get("PGCDC_SLOT", DEFAULT_SLOT))
    p.add_argument("--publication", default=DEFAULT_PUBLICATION)
    p.add_argument("--batch-size", type=int, default=500,
                   help="max rows peeked per poll (grows automatically "
                        "when one transaction straddles the window)")
    p.add_argument("--max-batch-bytes", type=int, default=0,
                   help="micro-batch byte budget: clip each flush to "
                        "complete transactions within this many bytes of "
                        "decoded payload (0 = unbounded)")
    p.add_argument("--poll-seconds", type=float, default=1.0)
    p.add_argument("--max-poll-seconds", type=float, default=None,
                   help="cap for idle backoff (default 10x --poll-seconds)")
    p.add_argument("--idle-backoff", type=float, default=2.0,
                   help="multiplier applied to the idle sleep after each "
                        "empty poll, capped by --max-poll-seconds")
    p.add_argument("--once", action="store_true",
                   help="drain the slot until caught up, then exit")
    p.add_argument("--max-batches", type=int, default=0,
                   help="stop after N peek iterations (0 = unbounded)")
    p.add_argument("--no-slot-advance", action="store_true",
                   help="crash simulation: flush bronze but do not advance "
                        "the slot (the next run replays the window and must "
                        "converge)")
    a = p.parse_args(argv)
    if not a.dsn:
        p.error("--dsn (or DATABASE_URL) is required")
    return run_pgcdc(a.dsn, a.lake, a.migrations,
                     watermark_path=a.watermark or None,
                     slot=a.slot, publication=a.publication,
                     batch_size=a.batch_size, poll_seconds=a.poll_seconds,
                     once=a.once, max_batches=a.max_batches,
                     no_slot_advance=a.no_slot_advance,
                     max_batch_bytes=a.max_batch_bytes,
                     max_poll_seconds=a.max_poll_seconds,
                     idle_backoff=a.idle_backoff)


if __name__ == "__main__":  # pragma: no cover
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    raise SystemExit(main())

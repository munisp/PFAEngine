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


def run_pgcdc(dsn: str, lake: str | Path,
              migrations_dir: str | Path = DEFAULT_MIGRATIONS,
              watermark_path: str | Path | None = None,
              slot: str = DEFAULT_SLOT,
              publication: str = DEFAULT_PUBLICATION,
              batch_size: int = 500, poll_seconds: float = 1.0,
              once: bool = False, max_batches: int = 0,
              no_slot_advance: bool = False,
              source: "PGLogicalSource | None" = None) -> int:
    """Peek -> apply -> flush -> advance loop.

    once: stop when a peek returns fewer than batch_size rows (caught up).
    max_batches: stop after N peek iterations (0 = unbounded); bounded
    mode for live runs / CI. no_slot_advance simulates a crash between
    bronze flush and slot advance (the next run replays the window)."""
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

    source_ns = f"pgcdc/{src.slot}"
    truncated: set[str] = set()
    batches = 0
    log.info("pgcdc following slot=%r lake=%s batch=%d poll=%gs%s",
             src.slot, lake, batch_size, poll_seconds,
             " (once)" if once else "")
    try:
        while not stop["flag"]:
            changes = src.peek(batch_size)
            batches += 1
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
            if (once and len(changes) < batch_size) or (
                    max_batches and batches >= max_batches):
                break
            if not changes:
                time.sleep(poll_seconds)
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
    p.add_argument("--batch-size", type=int, default=500)
    p.add_argument("--poll-seconds", type=float, default=1.0)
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
                     no_slot_advance=a.no_slot_advance)


if __name__ == "__main__":  # pragma: no cover
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    raise SystemExit(main())

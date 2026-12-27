"""Lakehouse orchestrator: bronze extract -> DuckDB silver -> gold ->
Postgres `analytics` schema export (so BI tools query Postgres, never
parquet, and credentials/row counts stay governed).

Least-privilege DSN split (db/migrations/0016_analytics_read_role.sql):
the bronze extract is SELECT-only and runs as pfaengine_read
(--read-dsn / ANALYTICS_READ_DATABASE_URL); the gold export runs as
pfaengine_analytics (--export-dsn / ANALYTICS_DATABASE_URL). Both fall
back to --dsn / DATABASE_URL for local dev.

Usage:
    python3 run.py --dsn postgres://... --lake ./lake
    ANALYTICS_READ_DATABASE_URL=postgres://pfaengine_read:...@... \
    ANALYTICS_DATABASE_URL=postgres://pfaengine_analytics:...@... \
        python3 run.py --lake ./lake
    python3 run.py --lake ./lake --skip-extract     # rebuild models only
    python3 run.py --lake ./lake --skip-export      # models only, no pg
    python3 run.py --lake ./lake --skip-extract --incremental
        # CDC mode: rebuild only models whose upstream bronze tables have
        # new CDC events since the last run (see docs/CDC.md); falls back
        # to a full rebuild when the CDC watermark/state is missing.

Exit code is non-zero if the extract fails entirely, if any model SQL
fails, or if the export fails. Per-table bronze errors are tolerated
(see extract_full.py) and surfaced in the manifest.
"""
from __future__ import annotations

import argparse
import json
import logging
import os
import re
import sys
from datetime import datetime, timezone
from pathlib import Path

import lakeio

log = logging.getLogger("analytics.run")

HERE = Path(__file__).resolve().parent
SILVER_DIR = HERE / "models" / "silver"
GOLD_DIR = HERE / "models" / "gold"

# CDC dependency map (docs/CDC.md). bronze table -> silver models that
# read it; silver model -> gold models that read it; plus gold models
# that read bronze directly. Kept in sync with models/** by the
# dependency-map unit test in cdc_test.py (it re-derives the map from the
# SQL and fails if this drifts). Conservative: an unknown dirty table
# rebuilds EVERYTHING.
TABLE_TO_SILVER: dict[str, tuple[str, ...]] = {
    "person": ("01_members",),
    "member": ("01_members",),
    "rsa_account": ("01_members",),
    "contribution": ("02_contributions",),
    "contribution_schedule": ("02_contributions", "03_employers"),
    "employer": ("03_employers",),
    "ops_case": ("04_cases",),
    "fund": ("05_funds_nav",),
    "fund_price": ("05_funds_nav",),
    "unit_holding": ("05_funds_nav",),
    "unit_holding_snapshot": ("05_funds_nav",),  # 0043 holdings history
    "state_snapshot": ("06_kyc_sessions",),
}
SILVER_TO_GOLD: dict[str, tuple[str, ...]] = {
    "01_members": ("01_member_growth_daily", "07_retirement_pipeline"),
    "02_contributions": ("02_contribution_monthly_by_employer",
                         "06_employer_remittance_health"),
    "03_employers": ("02_contribution_monthly_by_employer",
                     "06_employer_remittance_health"),
    "04_cases": ("04_case_sla_compliance",),
    "05_funds_nav": ("03_fund_aum_daily",),
    "06_kyc_sessions": ("05_kyc_funnel",),
}
TABLE_TO_GOLD_DIRECT: dict[str, tuple[str, ...]] = {
    "benefit_claim": ("07_retirement_pipeline",),
}

# Inverse of SILVER_TO_GOLD: gold model -> silver models it reads. A gold
# model can read silvers whose upstream bronze tables are NOT dirty (e.g.
# gold_02 joins silver_employers); because every run builds models in a
# fresh in-memory DuckDB, those silvers must be rebuilt in the same run
# even when only one of their siblings is dirty. Deriving this from
# SILVER_TO_GOLD keeps it covered by the dependency-map drift test in
# cdc_test.py (which re-derives both directions from the model SQL).
GOLD_TO_SILVER: dict[str, tuple[str, ...]] = {
    g: tuple(s for s, golds in SILVER_TO_GOLD.items() if g in golds)
    for g in {g for golds in SILVER_TO_GOLD.values() for g in golds}
}

# Arrow -> Postgres type map for the analytics schema export, keyed by
# upper-cased str(pyarrow.DataType) of the DuckDB result schema (e.g.
# "int64", "string", "date32", "timestamp[us]"). Gold models are expected
# to only emit these column types (kobo stays BIGINT).
_PG_TYPES = {
    "INT8": "SMALLINT", "INT16": "SMALLINT", "INT32": "INTEGER",
    "INT64": "BIGINT",
    "UINT8": "SMALLINT", "UINT16": "INTEGER", "UINT32": "BIGINT",
    "UINT64": "NUMERIC",
    "STRING": "TEXT", "LARGE_STRING": "TEXT",
    "BOOL": "BOOLEAN",
    "DATE32": "DATE", "DATE64": "DATE",
    "DOUBLE": "DOUBLE PRECISION", "FLOAT": "DOUBLE PRECISION",
    "TIMESTAMP": "TIMESTAMPTZ", "TIMESTAMP_S": "TIMESTAMPTZ",
    "TIMESTAMP WITH TIME ZONE": "TIMESTAMPTZ",
}


def _tune_duckdb(con) -> dict:
    """Apply DuckDB execution pragmas for the model build.

    Env overrides (docs/LAKEHOUSE-PERF.md):
      ANALYTICS_DUCKDB_THREADS        default: all cores
      ANALYTICS_DUCKDB_MEMORY         e.g. "2GB"; default: DuckDB's own
                                      (80% of RAM) — left untouched
      ANALYTICS_DUCKDB_PRESERVE_ORDER "true" to keep DuckDB's default;
                                      default "false"

    preserve_insertion_order=false is safe here: models are pure
    CREATE OR REPLACE TABLE AS SELECT over parquet with no ORDER BY
    contract — silver dedupes explicitly via row_number() — and the gold
    export makes no row-order promise. Disabling it lets DuckDB vectorise
    the windowed dedupe/aggregation without order-preserving barriers
    (measured in docs/LAKEHOUSE-PERF.md). Returns the applied settings.
    """
    applied: dict = {}
    threads = os.environ.get("ANALYTICS_DUCKDB_THREADS", "").strip()
    if threads:
        con.execute(f"SET threads = {int(threads)}")
        applied["threads"] = int(threads)
    memory = os.environ.get("ANALYTICS_DUCKDB_MEMORY", "").strip()
    if memory:
        if not re.match(r"^\d+(\.\d+)?\s*(KB|MB|GB|TB|B)$",
                        memory, re.IGNORECASE):
            raise ValueError(f"bad ANALYTICS_DUCKDB_MEMORY: {memory!r}")
        con.execute(f"SET memory_limit = '{memory}'")
        applied["memory_limit"] = memory
    preserve = os.environ.get(
        "ANALYTICS_DUCKDB_PRESERVE_ORDER", "false").strip().lower()
    val = "true" if preserve in ("1", "true", "yes", "on") else "false"
    con.execute(f"SET preserve_insertion_order = {val}")
    applied["preserve_insertion_order"] = val
    return applied


def _load_models(model_dir: Path,
                 only: set[str] | None = None) -> list[tuple[str, str]]:
    """(name, sql) pairs sorted by filename. `only` filters by stem."""
    return [(p.stem, p.read_text()) for p in sorted(model_dir.glob("*.sql"))
            if only is None or p.stem in only]


def build_models(con, lake: str | Path,
                 silver_only: set[str] | None = None,
                 gold_only: set[str] | None = None) -> list[str]:
    """Run silver then gold SQL (alphabetical = dependency order) against
    the bronze parquet lake. Returns the gold table names built.
    silver_only/gold_only restrict which model files run (incremental
    mode); None means all (full refresh).

    DuckDB reads parquet from a local path, so in LAKE_URI mode the lake
    must be fs-backed (lakeio.local_root raises a clear error otherwise);
    extraction and CDC writes support every OpenDAL backend."""
    lake = str(lakeio.open_lake(lake).local_root().resolve())
    for layer, mdir, only in (("silver", SILVER_DIR, silver_only),
                              ("gold", GOLD_DIR, gold_only)):
        for name, sql in _load_models(mdir, only):
            sql = sql.replace("{{LAKE}}", lake)
            try:
                con.execute(sql)
            except Exception as exc:
                raise RuntimeError(f"{layer}/{name}.sql failed: {exc}") from exc
            tbl = _table_name(sql)
            n = con.execute(f"SELECT count(*) FROM {tbl}").fetchone()[0]
            log.info("%-7s %-40s rows=%d", layer, tbl, n)
    return [_table_name(sql) for _, sql in _load_models(GOLD_DIR, gold_only)]


def _table_name(sql: str) -> str:
    m = re.search(r"CREATE\s+OR\s+REPLACE\s+TABLE\s+(\w+)", sql, re.IGNORECASE)
    if not m:
        raise ValueError("model SQL must start with CREATE OR REPLACE TABLE <name>")
    return m.group(1)


# ---- incremental (CDC) mode ----

_STATE_FILE = "_incremental_state.json"
_WM_REL = "bronze/cdc_watermark.json"


def _wm_store(lake: str | Path):
    """Where the CDC watermark lives: (lio, rel) inside the lake, or
    (None, local Path) when CDC_WATERMARK_PATH overrides it (the override
    is always a plain local file)."""
    override = os.environ.get("CDC_WATERMARK_PATH", "")
    if override:
        return None, Path(override)
    return lakeio.open_lake(lake), _WM_REL


def _read_json(lio, rel) -> dict | None:
    """Read a JSON document from a (lio, rel) or (None, Path) store."""
    try:
        if lio is None:
            p = Path(rel)
            return json.loads(p.read_text()) if p.exists() else None
        return json.loads(lio.read_text(rel)) if lio.exists(rel) else None
    except (ValueError, OSError):
        return None


def _write_json(lio, rel, doc: dict) -> None:
    text = json.dumps(doc, indent=2)
    if lio is None:
        p = Path(rel)
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text)
    else:
        lio.write_text(rel, text)


def select_models(dirty_tables: set[str]) -> tuple[set[str], set[str]] | None:
    """Map dirty bronze tables -> (silver stems, gold stems) to rebuild.

    Conservative: returns None ("rebuild everything") when any dirty
    table is not in the dependency map — a missed edge is far worse than
    a redundant rebuild. Empty input -> empty sets (nothing to do)."""
    silver: set[str] = set()
    gold: set[str] = set()
    for t in dirty_tables:
        s = TABLE_TO_SILVER.get(t, ())
        g = TABLE_TO_GOLD_DIRECT.get(t, ())
        if not s and not g:
            log.warning("table %r not in CDC dependency map — full rebuild", t)
            return None
        silver.update(s)
        gold.update(g)
    for s in silver:
        gold.update(SILVER_TO_GOLD.get(s, ()))
    # Gold models are rebuilt in a fresh DuckDB session, so every silver
    # table they read must exist in-session — rebuild those silvers too,
    # even when their upstream bronze tables are clean (silver rebuilds
    # are cheap, deterministic passes over bronze).
    for g in list(gold):
        silver.update(GOLD_TO_SILVER.get(g, ()))
    return silver, gold


def _watermark_path(lake: str | Path) -> str:
    """Display string for logs/errors."""
    override = os.environ.get("CDC_WATERMARK_PATH", "")
    return override or f"{lake}/bronze/cdc_watermark.json"


def dirty_tables_since_last_run(lake: str | Path) -> set[str] | None:
    """Bronze tables with CDC events newer than the last incremental run.

    None => CDC watermark unavailable (consumer never ran / file lost):
    the caller must fall back to a full rebuild. An empty set => fully
    caught up; the run is a no-op."""
    lio, wm_rel = _wm_store(lake)
    wm = _read_json(lio, wm_rel)
    if wm is None:
        return None
    tables = wm.get("tables", {})
    # The run state file always lives in the lake (never the override).
    state = _read_json(lakeio.open_lake(lake), f"bronze/{_STATE_FILE}") or {}
    seen: dict = state.get("tables", {})
    return {t for t, meta in tables.items()
            if meta.get("last_seq", 0) > seen.get(t, -1)}


def mark_incremental_run(lake: str | Path) -> None:
    """Snapshot the consumer watermark's per-table last_seq as processed."""
    lio, wm_rel = _wm_store(lake)
    wm = _read_json(lio, wm_rel)
    if wm is None:
        return
    tables = wm.get("tables", {})
    state = {"run_at": datetime.now(timezone.utc).isoformat(),
             "tables": {t: m.get("last_seq", 0) for t, m in tables.items()}}
    _write_json(lakeio.open_lake(lake), f"bronze/{_STATE_FILE}", state)


def clear_cdc_partitions(lake: str | Path, tables: set[str]) -> int:
    """Remove CDC compacted partitions (dt=9999-12-31) for `tables`.

    Called after a successful FULL extract: the fresh extract is
    authoritative and newer than any prior CDC state, and the CDC
    consumer re-seeds its compacted partition from the new extract
    partitions on the next event. Tables the extract failed on keep
    their CDC state (stale CDC beats an empty placeholder)."""
    lio = lakeio.open_lake(lake)
    removed = 0
    for t in tables:
        crel = f"bronze/{t}/dt=9999-12-31"
        if lio.dir_exists(crel):
            lio.remove_dir(crel)
            removed += 1
            log.info("cleared CDC compacted partition for %s "
                     "(full extract is authoritative)", t)
    return removed


# ---- lineage (docs/ANALYTICS.md gap #4) ----

LINEAGE_REL = "lineage.json"


def build_lineage(gold_tables: list[str],
                  gold_counts: dict | None = None) -> dict:
    """The lake's lineage document: model inventory, the curated
    table->model dependency map (the same map that drives CDC incremental
    rebuilds, so it cannot drift silently — lineage_test.py re-derives it
    from the SQL and fails on drift), and a pointer to the run manifest.
    """
    silver = [stem for stem, _ in _load_models(SILVER_DIR)]
    gold = [stem for stem, _ in _load_models(GOLD_DIR)]
    return {
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "models": {"silver": silver, "gold": gold},
        "tables": {  # model stem -> lake/warehouse table it builds
            "silver": {s: f"silver_{s.split('_', 1)[1]}" for s in silver},
            "gold": {g: f"gold_{g.split('_', 1)[1]}" for g in gold},
        },
        "dependencies": {
            "table_to_silver": {k: list(v) for k, v in TABLE_TO_SILVER.items()},
            "silver_to_gold": {k: list(v) for k, v in SILVER_TO_GOLD.items()},
            "table_to_gold_direct": {k: list(v)
                                     for k, v in TABLE_TO_GOLD_DIRECT.items()},
        },
        "run_manifest": "bronze/_manifest.json",
        "gold_rows": gold_counts or {},
        "gold_tables_built": gold_tables,
    }


def write_lineage(lake: str | Path, gold_tables: list[str],
                  gold_counts: dict | None = None) -> dict:
    """Write lake/lineage.json through the lake I/O adapter (so the S3
    mirror / OpenDAL backends get it too) and return the document."""
    doc = build_lineage(gold_tables, gold_counts)
    lakeio.open_lake(lake).write_text(
        LINEAGE_REL, json.dumps(doc, indent=2))
    log.info("wrote %s (%d silver, %d gold models)", LINEAGE_REL,
             len(doc["models"]["silver"]), len(doc["models"]["gold"]))
    return doc


def export_gold(con, dsn: str, gold_tables: list[str]) -> dict:
    """Full-refresh each gold table into the Postgres `analytics` schema.

    Strategy: CREATE SCHEMA IF NOT EXISTS; DROP + CREATE per model with a
    type-mapped DDL; bulk COPY via psycopg2. Read-only consumers (Grafana,
    analytics-svc) always see a complete table — drops and reloads happen
    inside one transaction per table so there is no empty-window.
    """
    import psycopg2
    from psycopg2.extras import execute_values

    counts = {}
    conn = psycopg2.connect(dsn)
    try:
        with conn:
            with conn.cursor() as cur:
                cur.execute("CREATE SCHEMA IF NOT EXISTS analytics")
        for tbl in gold_tables:
            res = con.execute(f"SELECT * FROM {tbl}")
            # duckdb 2.0 renamed fetch_arrow_table -> to_arrow_table;
            # requirements pin duckdb>=1.1, so support both spellings.
            arrow = (res.fetch_arrow_table() if hasattr(res, "fetch_arrow_table")
                     else res.to_arrow_table())
            cols = []
            for f in arrow.schema:
                base = str(f.type).upper()
                pg = _PG_TYPES.get(base)
                if pg is None:
                    if base.startswith("DECIMAL"):
                        pg = "NUMERIC"
                    elif base.startswith("TIMESTAMP"):
                        pg = "TIMESTAMPTZ"
                    else:
                        pg = "TEXT"
                cols.append((f.name, pg))
            ddl = ", ".join(f'"{n}" {t}' for n, t in cols)
            # to_pylist() yields row dicts — project values in schema order
            # (tuple(dict) would give the column names, not the values).
            names = [n for n, _ in cols]
            rows = [tuple(r[n] for n in names) for r in arrow.to_pylist()]
            with conn:  # one txn per table: no empty-window for readers
                with conn.cursor() as cur:
                    cur.execute(f'DROP TABLE IF EXISTS analytics."{tbl}"')
                    cur.execute(f'CREATE TABLE analytics."{tbl}" ({ddl})')
                    if rows:
                        # execute_values requires a single %s placeholder;
                        # it expands the per-row template itself.
                        execute_values(
                            cur, f'INSERT INTO analytics."{tbl}" VALUES %s',
                            rows, page_size=10_000)
            counts[tbl] = len(rows)
            log.info("export analytics.%-38s rows=%d", tbl, len(rows))
    finally:
        conn.close()
    return counts


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description="PFAEngine lakehouse runner")
    p.add_argument("--dsn", default=os.environ.get("DATABASE_URL", ""),
                   help="Postgres DSN — base default for both paths "
                        "(see --read-dsn / --export-dsn)")
    p.add_argument("--read-dsn",
                   default=os.environ.get("ANALYTICS_READ_DATABASE_URL", ""),
                   help="Bronze-extract source DSN — least-privilege "
                        "pfaengine_read role (0016); defaults to --dsn")
    p.add_argument("--export-dsn",
                   default=os.environ.get("ANALYTICS_DATABASE_URL", ""),
                   help="Gold export target DSN — pfaengine_analytics "
                        "role (0016); defaults to --dsn")
    p.add_argument("--lake", default=os.environ.get("LAKE_DIR", "./lake"))
    p.add_argument("--migrations", default="db/migrations")
    p.add_argument("--ds", default=None, help="partition date YYYY-MM-DD")
    p.add_argument("--skip-extract", action="store_true")
    p.add_argument("--skip-export", action="store_true")
    p.add_argument("--incremental", action="store_true",
                   help="CDC mode: rebuild only models whose upstream tables "
                        "have new events in the CDC watermark since the last "
                        "run; export only the affected gold tables. Falls "
                        "back to a full rebuild when CDC state is missing.")
    a = p.parse_args(argv)

    import duckdb

    # Least-privilege split (0016): the extract reads every operational
    # table as pfaengine_read; the export writes the analytics schema as
    # pfaengine_analytics. Neither needs superuser.
    read_dsn = a.read_dsn or a.dsn
    export_dsn = a.export_dsn or a.dsn

    if not a.skip_extract:
        sys.path.insert(0, str(HERE))
        from extract_full import extract_all
        manifest = extract_all(read_dsn, a.lake, a.migrations, a.ds)
        if manifest["errors"]:
            log.warning("extract finished with %d table errors: %s",
                        len(manifest["errors"]), list(manifest["errors"]))
        # Fresh extract supersedes CDC-compacted state (docs/CDC.md).
        clear_cdc_partitions(a.lake, set(manifest["tables"]))

    silver_only = gold_only = None
    if a.incremental:
        dirty = dirty_tables_since_last_run(a.lake)
        if dirty is None:
            log.warning("incremental: no CDC watermark at %s — "
                        "falling back to FULL rebuild", _watermark_path(a.lake))
        elif not dirty:
            log.info("incremental: no new CDC events — nothing to do")
            return 0
        else:
            selected = select_models(dirty)
            if selected is None:
                log.warning("incremental: unmapped dirty table — FULL rebuild")
            else:
                silver_only, gold_only = selected
                log.info("incremental: dirty=%s -> silver=%s gold=%s",
                         sorted(dirty), sorted(silver_only), sorted(gold_only))

    con = duckdb.connect()  # in-memory compute over the parquet lake
    try:
        log.info("duckdb tuned: %s", _tune_duckdb(con))
        gold = build_models(con, a.lake,
                            silver_only=silver_only, gold_only=gold_only)
    finally:
        pass

    # Lineage artefact (gap #4): models inventory + dependency map +
    # manifest reference, refreshed every run. Row counts are
    # best-effort (incremental runs may skip untouched models).
    gold_counts: dict = {}
    for t in gold:
        try:
            gold_counts[t] = con.execute(
                f"SELECT count(*) FROM {t}").fetchone()[0]
        except Exception:  # noqa: BLE001 — lineage must never break a run
            log.debug("lineage: no row count for %s", t)
    write_lineage(a.lake, gold, gold_counts)

    if not a.skip_export:
        if not export_dsn:
            log.error("--export-dsn (or ANALYTICS_DATABASE_URL / "
                      "DATABASE_URL) required for export")
            return 2
        # Transactional swap per table (export_gold) — incremental mode
        # exports only the affected gold tables, leaving the rest of the
        # analytics schema untouched.
        export_gold(con, export_dsn, gold)
    con.close()
    if a.incremental:
        mark_incremental_run(a.lake)
    log.info("lakehouse run complete: %d gold models", len(gold))
    return 0


if __name__ == "__main__":
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    sys.exit(main())

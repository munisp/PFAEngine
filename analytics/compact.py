"""Bronze small-file compaction.

Watermark-incremental extracts (extract_full.py) append one parquet file
per run per table partition (`part-<epoch_ms>.parquet`), and the CDC
consumer rewrites its compacted partition on every flush. Over weeks
that leaves partitions full of tiny files — every DuckDB silver build
then pays per-file open/read overhead, and object stores pay per-GET
latency (measured in docs/LAKEHOUSE-PERF.md).

compact.py merges the parquet files of each bronze partition into ONE
file with an explicit target row-group size:

    lake/bronze/<table>/dt=<ds>/part-*.parquet
        -> lake/bronze/<table>/dt=<ds>/part-compacted.parquet

Safety / atomicity contract:
  * The merged file is written to a STAGING dir
    (`dt=<ds>.compact-tmp/`) first. Staging names never match the
    `dt=*` glob the silver models read, so a crash mid-write leaves no
    visible partial state — just an orphan staging dir, which the next
    run cleans up.
  * Only after the staged file is complete are the old files removed
    and the staged file swapped into place (os.replace locally;
    rename-or-copy+delete via lakeio on object stores). The window
    between "old files removed" and "new file in place" is small but
    non-zero — this is atomic-ish, like the rest of the lake
    (docs/ANALYTICS.md); run compaction when no extract/CDC flush is
    writing the same partitions, or accept that a concurrent reader may
    briefly see the partition missing (run.py full refresh rebuilds).
  * Compaction never changes row CONTENT: it is a physical merge
    (concat + re-encode), verified by row-count and hash checks in
    compact_test.py. The silver dedupe contract (latest dt wins) is
    unaffected because dt values are untouched.
  * The CDC compacted partition (dt=9999-12-31) is a single file
    maintained by the consumer and is always skipped.
  * Partitions with fewer than --min-files parquet files are skipped
    (nothing to merge).

Lineage: each run appends a "compaction" entry to lake/lineage.json
(read-modify-write, preserving everything run.py wrote there).

Usage:
    python3 analytics/compact.py --lake ./lake [--table member] \
        [--dry-run] [--min-files 2] [--row-group-size 100000]
"""
from __future__ import annotations

import argparse
import json
import logging
import os
import re
import time
from datetime import datetime, timezone
from pathlib import Path

import pyarrow as pa

import lakeio

log = logging.getLogger("analytics.compact")

HERE = Path(__file__).resolve().parent

# Matches extract/CDC output files; anything else (e.g. .tmp) is left alone.
_PART_RE = re.compile(r"^dt=(?P<ds>.+)$")
DEFAULT_ROW_GROUP_SIZE = 100_000

# Staging suffix: never matches the dt=* glob silver models read.
_STAGING_SUFFIX = ".compact-tmp"


def _staging_partition(partition: str) -> str:
    return f"{partition}{_STAGING_SUFFIX}"


def find_partitions(lio: "lakeio.LakeIO",
                    table: str | None = None) -> list[tuple[str, str]]:
    """All (table, partition-ds) pairs under bronze/, excluding the CDC
    compacted partition and staging dirs."""
    import cdc_consumer as cdc  # local import: avoids a cycle at module load
    out: list[tuple[str, str]] = []
    tables = [table] if table else lio.list_dirs("bronze")
    for t in tables:
        for name in lio.list_dirs(f"bronze/{t}"):
            m = _PART_RE.match(name)
            if not m or name.endswith(_STAGING_SUFFIX):
                continue
            ds = m.group("ds")
            if f"dt={ds}" == cdc.CDC_PARTITION:
                continue
            out.append((t, ds))
    return sorted(out)


def partition_stats(lio: "lakeio.LakeIO", table: str, ds: str) -> dict:
    """File inventory of one partition (files, bytes, rows)."""
    import pyarrow.parquet as pq
    files = lio.glob(f"bronze/{table}/dt={ds}/*.parquet")
    total_bytes = 0
    total_rows = 0
    for f in files:
        meta = pq.read_metadata(_as_file(lio, f))
        total_rows += meta.num_rows
        total_bytes += len(lio.read_bytes(f))
    return {"table": table, "ds": ds, "files": len(files),
            "rows": total_rows, "bytes": total_bytes}


def _as_file(lio: "lakeio.LakeIO", rel: str):
    """A pyarrow-readable file object for a lake-relative parquet file."""
    import io
    return io.BytesIO(lio.read_bytes(rel))


def _read_partition(lio: "lakeio.LakeIO", table: str, ds: str) -> pa.Table:
    """Concatenate every parquet file of a partition (schema-evolution
    tolerant, mirroring the silver union_by_name contract)."""
    import pyarrow.parquet as pq
    import cdc_consumer as cdc
    files = lio.glob(f"bronze/{table}/dt={ds}/*.parquet")
    tables = [pq.read_table(_as_file(lio, f)) for f in files]
    if not tables:
        return pa.table({})
    unified = pa.unify_schemas([t.schema for t in tables],
                               promote_options="permissive")
    return pa.concat_tables(
        # _safe_cast aligns to the unified schema, filling columns a
        # file lacks with nulls (schema evolution between extracts).
        [cdc._safe_cast(t, unified) for t in tables],
        promote_options="permissive")


def compact_partition(lio: "lakeio.LakeIO", table: str, ds: str,
                      row_group_size: int | None = None,
                      dry_run: bool = False) -> dict:
    """Merge one partition's parquet files into a single compacted file.

    dry_run performs the full read + re-encode in memory and reports the
    real before/after byte counts, but writes nothing to the lake.
    Returns a result dict for the lineage entry.
    """
    import io
    import pyarrow.parquet as pq

    stats = partition_stats(lio, table, ds)
    result = dict(stats)
    result.update({"dry_run": dry_run, "skipped": False})
    if stats["files"] == 0:
        result.update({"skipped": True, "reason": "no parquet files"})
        return result

    merged = _read_partition(lio, table, ds)
    write_opts = lakeio.parquet_write_options(
        row_group_size=row_group_size or DEFAULT_ROW_GROUP_SIZE)
    buf = io.BytesIO()
    pq.write_table(merged, buf, **write_opts)
    new_bytes = len(buf.getvalue())
    result.update({"rows_merged": merged.num_rows,
                   "new_bytes": new_bytes,
                   "row_group_size": write_opts.get("row_group_size"),
                   "compression": write_opts.get("compression")})
    if dry_run:
        return result

    final_rel = f"bronze/{table}/dt={ds}/part-compacted.parquet"
    staging_rel = (f"bronze/{table}/{_staging_partition(f'dt={ds}')}"
                   "/part-compacted.parquet")
    # 1. Stage the merged file OUTSIDE the dt=* read path.
    lio.write_bytes(staging_rel, buf.getvalue())
    # 2. Remove the old small files, then swap the staged file in.
    for f in lio.glob(f"bronze/{table}/dt={ds}/*.parquet"):
        lio.delete_file(f)
    lio.replace(staging_rel, final_rel)
    try:  # staging dir is now empty; best-effort cleanup
        lio.remove_dir(f"bronze/{table}/{_staging_partition(f'dt={ds}')}")
    except Exception:  # noqa: BLE001 — cleanup must never fail the run
        pass
    result["files_after"] = 1
    log.info("compact %s/dt=%s: %d files %dB -> 1 file %dB (%d rows)",
             table, ds, stats["files"], stats["bytes"], new_bytes,
             merged.num_rows)
    return result


def _update_lineage(lio: "lakeio.LakeIO", entry: dict) -> None:
    """Add/refresh the "compaction" section of lake/lineage.json,
    preserving whatever run.py last wrote there."""
    rel = "lineage.json"
    doc: dict = {}
    if lio.exists(rel):
        try:
            doc = json.loads(lio.read_text(rel))
        except (ValueError, OSError):
            doc = {}
    doc["compaction"] = entry
    lio.write_text(rel, json.dumps(doc, indent=2))


def compact_lake(lake: str | Path, table: str | None = None,
                 min_files: int = 2,
                 row_group_size: int | None = None,
                 dry_run: bool = False) -> dict:
    """Compact every eligible bronze partition. Returns the run summary
    (also written to lineage.json unless the lake has none and dry_run
    is set — a dry run against an empty lake creates nothing)."""
    lio = lakeio.open_lake(lake)
    started = time.monotonic()
    results = []
    for t, ds in find_partitions(lio, table):
        stats = partition_stats(lio, t, ds)
        if stats["files"] < min_files:
            log.debug("skip %s/dt=%s: %d file(s) < min_files=%d",
                      t, ds, stats["files"], min_files)
            continue
        results.append(compact_partition(lio, t, ds,
                                         row_group_size=row_group_size,
                                         dry_run=dry_run))
    summary = {
        "ran_at": datetime.now(timezone.utc).isoformat(),
        "dry_run": dry_run,
        "min_files": min_files,
        "row_group_size": row_group_size or DEFAULT_ROW_GROUP_SIZE,
        "partitions": results,
        "files_before": sum(r["files"] for r in results),
        "files_after": 0 if dry_run else sum(
            r.get("files_after", r["files"]) for r in results),
        "bytes_before": sum(r["bytes"] for r in results),
        "bytes_after": sum(r.get("new_bytes", 0) for r in results),
        "elapsed_seconds": round(time.monotonic() - started, 3),
    }
    if results or lio.exists("lineage.json"):
        _update_lineage(lio, summary)
    log.info("compaction %s: %d partition(s), %d -> %d files, %d -> %d B "
             "in %.2fs", "(dry run) " if dry_run else "", len(results),
             summary["files_before"], summary["files_after"],
             summary["bytes_before"], summary["bytes_after"],
             summary["elapsed_seconds"])
    return summary


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(
        description="merge small bronze parquet files per partition")
    p.add_argument("--lake", default=os.environ.get("LAKE_DIR", "./lake"))
    p.add_argument("--table", default=None,
                   help="compact only this bronze table (default: all)")
    p.add_argument("--min-files", type=int, default=2,
                   help="only touch partitions with at least N files")
    p.add_argument("--row-group-size", type=int,
                   default=DEFAULT_ROW_GROUP_SIZE,
                   help="target rows per row group in the merged file")
    p.add_argument("--dry-run", action="store_true",
                   help="read + re-encode in memory, report, change nothing")
    a = p.parse_args(argv)
    summary = compact_lake(a.lake, table=a.table, min_files=a.min_files,
                           row_group_size=a.row_group_size,
                           dry_run=a.dry_run)
    print(json.dumps({k: v for k, v in summary.items()
                      if k != "partitions"}, indent=2))
    return 0


if __name__ == "__main__":  # pragma: no cover
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    raise SystemExit(main())

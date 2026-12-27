"""Benchmark harness for the lakehouse data plane.

Produces the MEASURED numbers quoted in docs/LAKEHOUSE-PERF.md. Every
subcommand is short (sandbox-friendly), uses a throwaway lake/database
area, and prints one JSON result object per measurement so runs can be
compared across changes.

    PYTHONPATH=/tmp/dbtlib python3 analytics/bench_perf.py parquet
    PYTHONPATH=/tmp/dbtlib python3 analytics/bench_perf.py build
    PYTHONPATH=/tmp/dbtlib python3 analytics/bench_perf.py prune
    PYTHONPATH=/tmp/dbtlib python3 analytics/bench_perf.py extract \
        --dsn postgres://postgres@localhost:55432/perfd
    PYTHONPATH=/tmp/dbtlib python3 analytics/bench_perf.py cdc \
        --dsn postgres://postgres@localhost:55432/perfd

Nothing here mutates the repo; `extract`/`cdc` write bench rows into the
given database (ids prefixed `bench:`/`cdcbench:`) and clean up the CDC
replication slots they create. `cdc` deletes its bench rows at the end.
"""
from __future__ import annotations

import argparse
import json
import shutil
import sys
import tempfile
import time
from datetime import date, datetime, timedelta, timezone
from pathlib import Path

import pyarrow as pa

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
MIGRATIONS = HERE.parent / "db" / "migrations"

TS = pa.timestamp("us", tz="UTC")


def _emit(name: str, **fields) -> None:
    print(json.dumps({"bench": name, **fields}, default=str))


# ---------------------------------------------------------------- parquet


def _synthetic_rows(n: int) -> pa.Table:
    ids = [f"m{i:08d}" for i in range(n)]
    base = datetime(2024, 1, 1, tzinfo=timezone.utc)
    return pa.table({
        "id": ids,
        "tenant_id": ["t1"] * n,
        "status": [["ACTIVE", "DORMANT", "EXITED"][i % 3] for i in range(n)],
        "fund_code": [["FUND_I", "FUND_II", "FUND_III", "FUND_IV"][i % 4]
                      for i in range(n)],
        "gross_kobo": pa.array([180_000_00 + i % 500_000 for i in range(n)],
                               type=pa.int64()),
        "created_at": pa.array(
            [base + timedelta(minutes=i) for i in range(n)], type=TS),
    })


def bench_parquet(rows: int = 300_000) -> None:
    import pyarrow.parquet as pq

    tbl = _synthetic_rows(rows)
    tmp = Path(tempfile.mkdtemp(prefix="bench-parquet-"))
    try:
        for compression in ("snappy", "zstd"):
            for rgs in (None, 100_000, 20_000):
                f = tmp / f"p-{compression}-{rgs}.parquet"
                t0 = time.perf_counter()
                opts = {"compression": compression}
                if rgs:
                    opts["row_group_size"] = rgs
                pq.write_table(tbl, f, **opts)
                write_s = time.perf_counter() - t0
                size = f.stat().st_size
                t0 = time.perf_counter()
                back = pq.read_table(f)
                read_s = time.perf_counter() - t0
                assert back.num_rows == rows
                meta = pq.read_metadata(f)
                _emit("parquet", rows=rows, compression=compression,
                      row_group_size=rgs, write_s=round(write_s, 3),
                      write_mb_s=round(tbl.nbytes / 1e6 / write_s, 1),
                      file_mb=round(size / 1e6, 2),
                      inmem_mb=round(tbl.nbytes / 1e6, 2),
                      read_s=round(read_s, 3),
                      row_groups=meta.num_row_groups)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


# ------------------------------------------------------------- build lake


def build_bench_lake(lake: Path, n_members: int = 40_000,
                     n_contrib: int = 200_000,
                     partitions: int = 12) -> dict:
    """Scaled version of lakehouse_test.write_fixture_lake: same schemas,
    realistic cardinalities, contribution split across `partitions`
    monthly dt= partitions (with ~5% re-extract overlap to exercise the
    dedupe path)."""
    import pyarrow.parquet as pq

    def w(table, data, ds, fname="part-full.parquet"):
        d = lake / "bronze" / table / f"dt={ds}"
        d.mkdir(parents=True, exist_ok=True)
        pq.write_table(pa.table(data), d / fname)

    base = datetime(2024, 1, 1, tzinfo=timezone.utc)
    n = n_members
    pins = [f"PIN{i:08d}" for i in range(n)]
    funds = ["FUND_II", "FUND_II", "FUND_III", "FUND_IV"]
    person = {
        "id": [f"p{i:08d}" for i in range(n)],
        "tenant_id": ["t1"] * n,
        "full_name": [f"Member {i}" for i in range(n)],
        "dob": pa.array([date(1960, 1, 1)] * n, type=pa.date32()),
        "phone": ["0801"] * n, "email": ["a@x.ng"] * n,
        "category": ["ACTIVE"] * n,
        "created_at": pa.array([base] * n, type=TS),
    }
    rsa = {
        "id": [f"r{i:08d}" for i in range(n)],
        "tenant_id": ["t1"] * n,
        "person_id": person["id"],
        "pin": pins,
        "pin_status": ["ISSUED"] * n,
        "fund_id": [funds[i % 4] for i in range(n)],
        "scheme_id": [None] * n,
        "status": ["ACTIVE"] * n,
        "contrib_rate_pct": [18] * n,
        "opened_at": pa.array([base] * n, type=TS),
    }
    member = {
        "id": [f"m{i:08d}" for i in range(n)],
        "tenant_id": ["t1"] * n,
        "pin": pins,
        "nin_hash": ["h"] * n, "bvn_hash": ["x"] * n,
        "status": ["ACTIVE"] * n,
        "fund_code": [funds[i % 4] for i in range(n)],
        "created_at": pa.array([base] * n, type=TS),
    }
    w("person", person, "2024-05-01")
    w("rsa_account", rsa, "2024-05-01")
    w("member", member, "2024-05-01")
    # ~5% of members re-extracted in a newer partition (dedupe exercise)
    k = max(1, n // 20)
    w("member", {c: v[:k] if isinstance(v, list) else v.slice(0, k)
                 for c, v in member.items()}, "2024-06-01")

    w("employer", {
        "id": [f"emp-{i}" for i in range(200)],
        "tenant_id": ["t1"] * 200,
        "rc_number": [f"RC{i}" for i in range(200)],
        "name": [f"Employer {i}" for i in range(200)],
        "contact": [None] * 200, "remittance_terms": [None] * 200,
        "compliance_state": ["COMPLIANT"] * 200,
        "registered_at": pa.array([base] * 200, type=TS),
    }, "2024-05-01")
    w("contribution_schedule", {
        "id": [f"sch-{i}" for i in range(200)],
        "tenant_id": ["t1"] * 200,
        "employer_id": [f"emp-{i}" for i in range(200)],
        "period": ["2024-05"] * 200,
        "status": ["POSTED"] * 200,
        "error_summary": [None] * 200,
        "uploaded_at": pa.array([base] * 200, type=TS),
        "posted_at": pa.array([base] * 200, type=TS),
    }, "2024-05-01")

    per = n_contrib // partitions
    for p in range(partitions):
        ds = f"2024-{p + 1:02d}-15"
        lo = p * per
        w("contribution", {
            "id": [f"c{i:09d}" for i in range(lo, lo + per)],
            "tenant_id": ["t1"] * per,
            "schedule_id": [f"sch-{i % 200}" for i in range(lo, lo + per)],
            "rsa_pin": [pins[i % n] for i in range(lo, lo + per)],
            "gross_kobo": pa.array(
                [180_000_00 + i % 250_000 for i in range(lo, lo + per)],
                type=pa.int64()),
            "employee_kobo": pa.array([80_000_00] * per, type=pa.int64()),
            "employer_kobo": pa.array([100_000_00] * per, type=pa.int64()),
            "voluntary_kobo": pa.array([0] * per, type=pa.int64()),
            "is_ppp": [False] * per,
            "created_at": pa.array(
                [base + timedelta(days=30 * p)] * per, type=TS),
        }, ds, fname=f"part-{p}.parquet")

    # small dimension/event tables the remaining models read
    w("fund", {"id": funds, "tenant_id": ["t1"] * 4,
               "name": funds, "currency": ["NGN"] * 4}, "2024-05-01")
    w("fund_price", {
        "fund_id": [f for f in funds for _ in range(30)],
        "price_date": pa.array(
            [date(2024, 5, 1) + timedelta(days=d) for _ in funds
             for d in range(30)], type=pa.date32()),
        "price_kobo": [150_00 + d for _ in funds for d in range(30)],
    }, "2024-05-01")
    w("unit_holding", {
        "rsa_id": [f"r{i:08d}" for i in range(n)],
        "fund_id": [funds[i % 4] for i in range(n)],
        "units_raw": [100_000_000] * n}, "2024-05-01")
    w("unit_holding_snapshot", {
        "tenant_id": ["t1"], "member_id": ["r00000000"],
        "fund_id": ["FUND_II"], "units_raw": [50_000_000],
        "as_of_date": pa.array([date(2024, 5, 30)], type=pa.date32()),
        "source": ["backfill"],
        "created_at": pa.array([base], type=TS)}, "2024-05-01")
    w("ops_case", {
        "id": [f"case-{i}" for i in range(2000)],
        "tenant_id": ["t1"] * 2000,
        "type": ["COMPLAINT"] * 2000,
        "subject": ["s"] * 2000,
        "member_id": [f"m{i % n:08d}" for i in range(2000)],
        "employer_id": [""] * 2000,
        "status": [["CLOSED", "OPEN"][i % 2] for i in range(2000)],
        "priority": ["P2"] * 2000, "queue": ["service"] * 2000,
        "assignee": [""] * 2000, "source": ["WEB"] * 2000,
        "due_at": pa.array([base] * 2000, type=TS),
        "sla_breached": [False] * 2000,
        "case_json": ["{}"] * 2000,
        "created_at": pa.array([base] * 2000, type=TS),
        "updated_at": pa.array([base] * 2000, type=TS)}, "2024-05-01")
    w("state_snapshot", {
        "kind": ["ekyc.session"] * 2000,
        "tenant_id": ["t1"] * 2000,
        "entity_id": [f"ky-{i}" for i in range(2000)],
        "payload": [
            json.dumps({"id": f"ky-{i}", "member_id": f"m{i % n:08d}",
                        "state": "DECIDED", "decision": "AUTO_APPROVE",
                        "nin_verified": True, "bvn_verified": True,
                        "liveness_score": 0.95,
                        "created_at": "2024-05-01T10:00:00Z",
                        "decided_at": "2024-05-01T10:05:00Z"})
            for i in range(2000)],
        "updated_at": pa.array([base] * 2000, type=TS)}, "2024-05-01")
    w("benefit_claim", {
        "id": [f"bc-{i}" for i in range(1000)],
        "tenant_id": ["t1"] * 1000,
        "rsa_id": [f"r{i:08d}" for i in range(1000)],
        "type": ["RETIREMENT"] * 1000,
        "amount_kobo": [5_000_000_00] * 1000,
        "state": ["APPROVED"] * 1000,
        "submitted_by": ["m1"] * 1000,
        "decided_by": ["staff-1"] * 1000,
        "decision_reason": [None] * 1000, "rule_version": ["v1"] * 1000,
        "custodian_ref": [None] * 1000,
        "submitted_at": pa.array([base] * 1000, type=TS),
        "decided_at": pa.array([base] * 1000, type=TS)}, "2024-05-01")
    return {"members": n, "contributions": n_contrib,
            "partitions": partitions}


def bench_build(n_members: int = 40_000, n_contrib: int = 200_000) -> None:
    import duckdb

    import run as lake_run

    tmp = Path(tempfile.mkdtemp(prefix="bench-build-"))
    try:
        shape = build_bench_lake(tmp, n_members, n_contrib)
        variants = (("default (preserve_insertion_order=true)", False),
                    ("tuned (_tune_duckdb defaults)", True))
        best = {label: float("inf") for label, _ in variants}
        rows = gold_n = applied = None
        for rep in range(3):  # alternate; keep min (noise-robust)
            for label, tune in variants:
                con = duckdb.connect()
                applied = (lake_run._tune_duckdb(con) if tune
                           else {"preserve_insertion_order":
                                 "true (default)"})
                t0 = time.perf_counter()
                gold = lake_run.build_models(con, tmp)
                best[label] = min(best[label], time.perf_counter() - t0)
                gold_n = len(gold)
                rows = con.execute(
                    "SELECT count(*) FROM silver_contributions"
                ).fetchone()[0]
                con.close()
        for label, _ in variants:
            _emit("build", variant=label, seconds=round(best[label], 3),
                  gold_models=gold_n, silver_contribution_rows=rows,
                  reps=3, **shape)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


# ---------------------------------------------------------------- pruning


def bench_prune(partitions: int = 30, rows_per: int = 100_000) -> None:
    import duckdb

    tmp = Path(tempfile.mkdtemp(prefix="bench-prune-"))
    try:
        base = date(2024, 1, 1)
        for p in range(partitions):
            ds = base + timedelta(days=p)
            d = tmp / "prune_bench" / f"dt={ds.isoformat()}"
            d.mkdir(parents=True, exist_ok=True)
            pa_tbl = pa.table({
                "id": [f"{p}-{i}" for i in range(rows_per)],
                "day": [ds.isoformat()] * rows_per,  # plain column twin
                "v": pa.array(list(range(rows_per)), type=pa.int64()),
                "payload": [f"payload-{p}-{i % 997}" for i in range(rows_per)],
            })
            import pyarrow.parquet as pq
            pq.write_table(pa_tbl, d / "part.parquet")
        con = duckdb.connect()
        glob = str(tmp / "prune_bench" / "dt=*" / "*.parquet")
        target = (base + timedelta(days=partitions // 2)).isoformat()
        con.execute(
            f"CREATE VIEW v AS SELECT * FROM read_parquet('{glob}',"
            " hive_partitioning = 1)")
        q = ("SELECT count(*), sum(v), sum(length(payload)) FROM v"
             " WHERE {col} = '" + target + "'")
        plan = con.execute("EXPLAIN " + q.format(col="dt")).fetchall()
        plan_txt = "\n".join(r[1] for r in plan)
        # DuckDB prints "Scanning Files: 1/30" on the parquet scan when
        # hive-partition pruning is pushed down to the file list.
        scan_line = next(
            (ln.strip().strip("│").strip() for ln in plan_txt.splitlines()
             if "Scanning Files" in ln), "")
        pushed = scan_line.startswith("Scanning Files: 1/")

        def timed(sql, reps=5):
            best = float("inf")
            for _ in range(reps):
                t0 = time.perf_counter()
                con.execute(sql).fetchall()
                best = min(best, time.perf_counter() - t0)
            return round(best, 4)

        pruned = timed(q.format(col="dt"))
        twin_col = timed(q.format(col="day"))
        full = timed("SELECT count(*), sum(v), sum(length(payload))"
                     " FROM v")
        _emit("prune", partitions=partitions, rows_per_partition=rows_per,
              dt_filter_pushdown_in_explain=pushed,
              pruned_s=pruned, same_filter_nonpartition_col_s=twin_col,
              full_scan_s=full, explain_scan_line=scan_line)
        con.close()
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


# ---------------------------------------------------------------- extract


def _pg(dsn: str):
    import psycopg2
    conn = psycopg2.connect(dsn)
    conn.autocommit = True
    return conn


def seed_persons(conn, prefix: str, n: int, batch: int = 5000) -> int:
    """Idempotently insert n person rows with ids '<prefix><i>'."""
    from psycopg2.extras import execute_values
    with conn.cursor() as cur:
        cur.execute("SELECT count(*) FROM person WHERE id LIKE %s",
                    (prefix + "%",))
        have = cur.fetchone()[0]
        if have >= n:
            return 0
        with conn.cursor() as wcur:
            for lo in range(have, n, batch):
                rows = [(f"{prefix}{i:08d}", "t1", f"Bench {i}",
                         date(1990, 1, 1), None, None, "ACTIVE")
                        for i in range(lo, min(lo + batch, n))]
                execute_values(
                    wcur,
                    "INSERT INTO person (id, tenant_id, full_name, dob,"
                    " phone, email, category) VALUES %s ON CONFLICT"
                    " (id) DO NOTHING", rows, page_size=batch)
    return n - have


def bench_extract(dsn: str, n: int = 50_000) -> None:
    import extract_full
    import lakeio  # noqa: F401  (path insert parity)

    tmp = Path(tempfile.mkdtemp(prefix="bench-extract-"))
    try:
        conn = _pg(dsn)
        seed_persons(conn, "bench:", n)
        tables = extract_full.enumerate_tables(MIGRATIONS)
        cols = tables["person"]["columns"]
        t0 = time.perf_counter()
        res = extract_full.extract_table(conn, "person", cols, tmp,
                                         ds="2024-06-01")
        elapsed = time.perf_counter() - t0
        _emit("extract", table="person", rows=res["rows"],
              seconds=round(elapsed, 3),
              rows_per_s=round(res["rows"] / elapsed),
              note="full-refresh table; includes parquet write")
        conn.close()
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


# -------------------------------------------------------------------- cdc


def bench_cdc(dsn: str, n: int = 20_000,
              batch_sizes: tuple[int, ...] = (100, 2000),
              txn_rows: int = 1000) -> None:
    import pgcdc

    tmp = Path(tempfile.mkdtemp(prefix="bench-cdc-"))
    try:
        conn = _pg(dsn)
        for size in batch_sizes:
            prefix = f"cdcbench{size}:"
            slot = f"bench_slot_{size}"
            with conn.cursor() as cur:
                cur.execute("SELECT pg_drop_replication_slot(slot_name)"
                            " FROM pg_replication_slots WHERE slot_name = %s",
                            (slot,))
            src = pgcdc.PGLogicalSource(dsn, slot=slot)
            wm_file = tmp / "bronze" / "cdc_watermark.json"
            before = json.loads(wm_file.read_text())["tables"].get(
                "person", {}).get("events", 0) if wm_file.exists() else 0
            seeded = seed_persons(conn, prefix, n, batch=txn_rows)
            t0 = time.perf_counter()
            rc = pgcdc.run_pgcdc(dsn, tmp, MIGRATIONS, slot=slot,
                                 batch_size=size, poll_seconds=0.05,
                                 once=True, source=src)
            elapsed = time.perf_counter() - t0
            wm = json.loads(wm_file.read_text())
            events = wm["tables"].get("person", {}).get("events",
                                                        0) - before
            src.close()
            with conn.cursor() as cur:
                cur.execute("SELECT pg_drop_replication_slot(%s)", (slot,))
            _emit("cdc", batch_size=size, seeded_rows=seeded,
                  applied_events=events, seconds=round(elapsed, 3),
                  changes_per_s=round(events / elapsed) if elapsed else 0,
                  rc=rc)
        with conn.cursor() as cur:
            cur.execute("DELETE FROM person WHERE id LIKE 'cdcbench%'")
        conn.close()
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def bench_compact(files: int = 60, rows_per: int = 10_000) -> None:
    """Small-file cost: query a partition of `files` tiny parquet files,
    compact to one file, query again."""
    import duckdb

    import compact

    tmp = Path(tempfile.mkdtemp(prefix="bench-compact-"))
    try:
        import pyarrow.parquet as pq
        d = tmp / "bronze" / "compact_bench" / "dt=2024-06-01"
        d.mkdir(parents=True)
        tbl = pa.table({
            "id": [f"m{i:08d}" for i in range(rows_per)],
            "v": pa.array(list(range(rows_per)), type=pa.int64()),
            "payload": [f"p{i % 991}" for i in range(rows_per)],
        })
        import lakeio
        opts = lakeio.parquet_write_options()  # lake default (zstd)
        for f in range(files):
            pq.write_table(tbl, d / f"part-{f:04d}.parquet", **opts)
        glob = str(d / "*.parquet")

        def query_time():
            con = duckdb.connect()
            try:
                t0 = time.perf_counter()
                n = con.execute(
                    f"SELECT count(*), sum(v) FROM read_parquet('{glob}',"
                    " hive_partitioning = 1, union_by_name = true)"
                ).fetchone()[0]
                return time.perf_counter() - t0, n
            finally:
                con.close()

        before, n_before = query_time()
        t0 = time.perf_counter()
        summary = compact.compact_lake(tmp, table="compact_bench")
        compact_s = time.perf_counter() - t0
        after, n_after = query_time()
        assert n_before == n_after == files * rows_per
        _emit("compact", files=files, rows_per_file=rows_per,
              query_before_s=round(before, 4), query_after_s=round(after, 4),
              compact_s=round(compact_s, 3),
              bytes_before=summary["bytes_before"],
              bytes_after=summary["bytes_after"],
              files_after=summary["files_after"])
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("bench", choices=["parquet", "build", "prune",
                                     "extract", "cdc", "compact"])
    p.add_argument("--dsn", default="")
    a = p.parse_args(argv)
    if a.bench == "parquet":
        bench_parquet()
    elif a.bench == "build":
        bench_build()
    elif a.bench == "prune":
        bench_prune()
    elif a.bench == "extract":
        bench_extract(a.dsn)
    elif a.bench == "cdc":
        bench_cdc(a.dsn)
    elif a.bench == "compact":
        bench_compact()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

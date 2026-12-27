"""compact.py unit tests — small-file merge, dry-run, CDC partition
safety, lineage entry, and crash-window staging.

    python3 -m unittest discover analytics        # from repo root
    (test_compact.py is the discovery shim for this file)
"""
from __future__ import annotations

import json
import shutil
import sys
import tempfile
import unittest
from pathlib import Path

import pyarrow as pa
import pyarrow.parquet as pq

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import cdc_consumer as cdc  # noqa: E402
import compact  # noqa: E402
import lakeio  # noqa: E402

T1 = pa.table({"id": [f"m{i}" for i in range(6)], "v": list(range(6))})
T2 = pa.table({"id": ["m6", "m7"], "v": [6, 7]})


def _write(lio, table, ds, name, tbl):
    lio.write_parquet(tbl, f"bronze/{table}/dt={ds}/{name}")


class CompactTestBase(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="compact-test-"))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.lio = lakeio.LocalLake(self.tmp)


class TestFindPartitions(CompactTestBase):
    def test_skips_cdc_partition_and_staging(self):
        _write(self.lio, "member", "2024-06-01", "a.parquet", T1)
        _write(self.lio, "member", "9999-12-31", "part-cdc.parquet", T1)
        _write(self.lio, "member", "2024-06-02.compact-tmp",
               "part-compacted.parquet", T1)
        self.assertEqual(compact.find_partitions(self.lio),
                         [("member", "2024-06-01")])


class TestCompactPartition(CompactTestBase):
    def test_merges_files_preserving_rows_and_rowgroups(self):
        _write(self.lio, "member", "2024-06-01", "part-1.parquet", T1)
        _write(self.lio, "member", "2024-06-01", "part-2.parquet", T2)
        _write(self.lio, "member", "2024-06-01", "part-3.parquet", T2)
        res = compact.compact_partition(self.lio, "member", "2024-06-01",
                                        row_group_size=4)
        self.assertFalse(res["skipped"])
        self.assertEqual(res["files"], 3)       # before
        self.assertEqual(res["files_after"], 1)  # after
        self.assertEqual(res["rows_merged"], 10)
        files = self.lio.glob("bronze/member/dt=2024-06-01/*.parquet")
        self.assertEqual(files,
                         ["bronze/member/dt=2024-06-01/part-compacted.parquet"])
        meta = pq.read_metadata(self.tmp / files[0])
        self.assertEqual(meta.num_rows, 10)
        self.assertEqual(meta.num_row_groups, 3)  # ceil(10/4)
        for rg in range(meta.num_row_groups - 1):
            self.assertEqual(meta.row_group(rg).num_rows, 4)
        got = pq.read_table(self.tmp / files[0])
        self.assertEqual(got.column("id").to_pylist(),
                         T1.column("id").to_pylist()
                         + T2.column("id").to_pylist()
                         + T2.column("id").to_pylist())
        # no staging dir left behind
        self.assertFalse(
            self.lio.dir_exists("bronze/member/dt=2024-06-01.compact-tmp"))

    def test_dry_run_changes_nothing_but_reports_real_sizes(self):
        _write(self.lio, "member", "2024-06-01", "part-1.parquet", T1)
        _write(self.lio, "member", "2024-06-01", "part-2.parquet", T2)
        res = compact.compact_partition(self.lio, "member", "2024-06-01",
                                        dry_run=True)
        self.assertTrue(res["dry_run"])
        self.assertEqual(res["files"], 2)          # unchanged on disk
        self.assertGreater(res["new_bytes"], 0)    # really re-encoded
        self.assertEqual(len(self.lio.glob(
            "bronze/member/dt=2024-06-01/*.parquet")), 2)
        self.assertFalse(
            self.lio.dir_exists("bronze/member/dt=2024-06-01.compact-tmp"))

    def test_schema_evolution_unifies_columns(self):
        t_new = pa.table({"id": ["m8"], "extra": ["x"]})
        _write(self.lio, "member", "2024-06-01", "part-1.parquet", T2)
        _write(self.lio, "member", "2024-06-01", "part-2.parquet", t_new)
        res = compact.compact_partition(self.lio, "member", "2024-06-01")
        self.assertEqual(res["rows_merged"], 3)
        got = self.lio.read_parquet(
            "bronze/member/dt=2024-06-01/part-compacted.parquet")
        self.assertIn("extra", got.column_names)
        self.assertEqual(got.column("extra").to_pylist(), [None, None, "x"])


class TestCompactLake(CompactTestBase):
    def test_min_files_and_lineage_entry(self):
        # eligible: 2 files; ineligible: single-file partition
        _write(self.lio, "member", "2024-06-01", "part-1.parquet", T1)
        _write(self.lio, "member", "2024-06-01", "part-2.parquet", T2)
        _write(self.lio, "member", "2024-06-02", "part-full.parquet", T2)
        _write(self.lio, "member", "9999-12-31", "part-cdc.parquet", T1)
        summary = compact.compact_lake(self.tmp)
        self.assertEqual(len(summary["partitions"]), 1)
        self.assertEqual(summary["partitions"][0]["ds"], "2024-06-01")
        self.assertEqual(summary["files_before"], 2)
        self.assertEqual(summary["files_after"], 1)
        # single-file and CDC partitions untouched
        self.assertTrue(self.lio.exists(
            "bronze/member/dt=2024-06-02/part-full.parquet"))
        self.assertTrue(self.lio.exists(
            "bronze/member/dt=9999-12-31/part-cdc.parquet"))
        # lineage.json entry, coexisting with run.py's document
        doc = json.loads(self.lio.read_text("lineage.json"))
        self.assertIn("compaction", doc)
        self.assertEqual(doc["compaction"]["files_after"], 1)

    def test_lineage_preserves_existing_document(self):
        self.lio.write_text("lineage.json", json.dumps({"models": {"gold": []}}))
        _write(self.lio, "member", "2024-06-01", "a.parquet", T1)
        _write(self.lio, "member", "2024-06-01", "b.parquet", T2)
        compact.compact_lake(self.tmp)
        doc = json.loads(self.lio.read_text("lineage.json"))
        self.assertEqual(doc["models"], {"gold": []})
        self.assertIn("compaction", doc)

    def test_dry_run_lake_changes_nothing(self):
        _write(self.lio, "member", "2024-06-01", "a.parquet", T1)
        _write(self.lio, "member", "2024-06-01", "b.parquet", T2)
        summary = compact.compact_lake(self.tmp, dry_run=True)
        self.assertTrue(summary["dry_run"])
        self.assertEqual(summary["files_after"], 0)
        self.assertEqual(len(self.lio.glob(
            "bronze/member/dt=2024-06-01/*.parquet")), 2)

    def test_table_filter(self):
        _write(self.lio, "member", "2024-06-01", "a.parquet", T1)
        _write(self.lio, "member", "2024-06-01", "b.parquet", T2)
        _write(self.lio, "fund", "2024-06-01", "a.parquet", T1)
        _write(self.lio, "fund", "2024-06-01", "b.parquet", T2)
        summary = compact.compact_lake(self.tmp, table="fund")
        self.assertEqual([r["table"] for r in summary["partitions"]],
                         ["fund"])
        self.assertEqual(len(self.lio.glob(
            "bronze/member/dt=2024-06-01/*.parquet")), 2)


if __name__ == "__main__":
    unittest.main()

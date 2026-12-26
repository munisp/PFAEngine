"""Wave 26 (docs/ML-A5-H9.md §6): the production extract carries
device_id — NULL on the employer-remittance contribution stream (honest:
no device context exists there) and set on the member-facing captures
(instant_topup / micropension_withdrawal, migration 0042).

Runs against a fake psycopg2 (no live DB needed): the fake connection
replays canned rows matching the real query shapes and asserts the
parquet the extract writes carries the device_id column end to end.
"""
from __future__ import annotations

import json
import sys
import tempfile
import types
import unittest
import unittest.mock
from pathlib import Path

import pyarrow.parquet as pq

from pfa_ml import extract


class _Desc:
    def __init__(self, name):
        self.name = name


_TXN_COLS = ["txn_id", "member_id", "kind", "amount_kobo", "channel",
             "state", "device_id", "ts"]
_MEMBER_COLS = ["member_id", "rsa_pin", "fund_id", "status"]

_TXN_ROWS = [
    # Employer remittance: no device context, honestly NULL.
    ("c-1", "m-1", "contribution", 500_000, None, None, None, 100),
    # Member-facing instant rail top-up with the captured device id.
    ("inst-1", "m-1", "instant_topup", 250_000, "paystack", None,
     "dev-client-7", 120),
    # Member-facing micropension withdrawal, device omitted (fail-open).
    ("w-1", "m-2", "withdrawal", 50_000, None, None, None, 130),
]

_MEMBER_ROWS = [("m-1", "pin-1", "F1", "active"),
                ("m-2", "pin-2", "F1", "active")]


class _FakeCursor:
    def __init__(self, conn):
        self.conn = conn
        self._rows = []
        self.description = []

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def execute(self, sql, params):
        self.conn.queries.append((sql, params))
        if "FROM contribution" in sql:
            self._rows, cols = _TXN_ROWS, _TXN_COLS
            assert "device_id" in sql, "transactions SQL must select device_id"
            assert "instant_topup" in sql and "micropension_withdrawal" in sql
        else:
            self._rows, cols = _MEMBER_ROWS, _MEMBER_COLS
        self.description = [_Desc(c) for c in cols]

    def fetchall(self):
        return self._rows


class _FakeConn:
    def __init__(self):
        self.queries = []
        self.closed = False

    def cursor(self):
        return _FakeCursor(self)

    def close(self):
        self.closed = True


class TestExtractDeviceColumn(unittest.TestCase):
    def test_transactions_sql_carries_device_id(self):
        sql = extract.EXTRACTION_SQL["transactions"]
        self.assertIn("device_id", sql)
        self.assertIn("instant_topup", sql)
        self.assertIn("micropension_withdrawal", sql)

    def test_extract_writes_device_id_column(self):
        fake = _FakeConn()
        fake_psycopg2 = types.SimpleNamespace(connect=lambda dsn: fake)
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.dict(sys.modules,
                                         {"psycopg2": fake_psycopg2}):
            counts = extract.extract("postgres://fake", "t1", tmp)
            self.assertEqual(counts["transactions"], 3)
            txns = pq.read_table(Path(tmp) / "transactions.parquet")
            self.assertIn("device_id", txns.column_names)
            col = txns.column("device_id").to_pylist()
            # NULL on the remittance row and the fail-open withdrawal;
            # the captured id on the member-facing instant top-up.
            self.assertEqual(col, [None, "dev-client-7", None])
            self.assertEqual(txns.column("kind").to_pylist(),
                             ["contribution", "instant_topup", "withdrawal"])
            manifest = json.loads(
                (Path(tmp) / "extract_manifest.json").read_text())
            self.assertEqual(manifest["counts"]["transactions"], 3)


if __name__ == "__main__":
    unittest.main()

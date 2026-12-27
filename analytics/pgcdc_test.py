"""pgcdc unit tests — no live Postgres required.

Covers: test_decoding text parsing (INSERT/UPDATE/DELETE/nulls/quoting/
ints/booleans/timestamps, old-key/new-tuple UPDATEs, TRUNCATE), the
publication filter, LSN math, and the peek-then-commit durability
contract (slot advance happens only after a durable bronze flush; a
crash in between replays and converges).

    python3 -m unittest discover analytics        # from repo root
    (test_pgcdc.py is the discovery shim for this file)
"""
from __future__ import annotations

import json
import shutil
import sys
import tempfile
import unittest
from pathlib import Path

import pyarrow.parquet as pq

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import cdc_consumer as cdc  # noqa: E402
import pgcdc  # noqa: E402

SLOT = "pgcdc_slot"

INSERT_LINE = ("table public.member: INSERT: id[text]:'M1' tenant_id[text]:'t1' "
               "pin[text]:'PIN1' nin_hash[text]:null status[text]:'ACTIVE' "
               "created_at[timestamp with time zone]:'2024-06-01 18:30:00+08'")
UPDATE_LINE = ("table public.fund_price: UPDATE: old-key: fund_id[text]:'F1' "
               "price_date[date]:'2024-06-01' price_kobo[bigint]:100000 "
               "new-tuple: fund_id[text]:'F1' price_date[date]:'2024-06-01' "
               "price_kobo[bigint]:250000")
DELETE_LINE = ("table public.contribution: DELETE: id[text]:'C9' "
               "gross_kobo[bigint]:1000 is_ppp[boolean]:true "
               "voluntary_kobo[bigint]:0")


class TestParseChange(unittest.TestCase):
    def test_insert_types_and_nulls(self):
        ev = pgcdc.parse_change(INSERT_LINE)
        self.assertEqual(ev["table"], "member")
        self.assertEqual(ev["op"], "c")
        self.assertEqual(ev["row"], {
            "id": "M1", "tenant_id": "t1", "pin": "PIN1",
            "nin_hash": None, "status": "ACTIVE",
            "created_at": "2024-06-01 18:30:00+08"})

    def test_update_takes_new_tuple(self):
        ev = pgcdc.parse_change(UPDATE_LINE)
        self.assertEqual(ev["op"], "u")
        self.assertEqual(ev["row"], {"fund_id": "F1",
                                     "price_date": "2024-06-01",
                                     "price_kobo": 250000})

    def test_delete_row_and_typed_values(self):
        ev = pgcdc.parse_change(DELETE_LINE)
        self.assertEqual(ev["op"], "d")
        self.assertEqual(ev["row"], {"id": "C9", "gross_kobo": 1000,
                                     "is_ppp": True, "voluntary_kobo": 0})

    def test_quoted_escapes(self):
        ev = pgcdc.parse_change(
            "table public.fund: INSERT: id[text]:'F1' "
            "name[text]:'O''Malley \"Fund\"' currency[text]:'NGN'")
        self.assertEqual(ev["row"]["name"], "O'Malley \"Fund\"")

    def test_truncate_and_control_lines(self):
        self.assertEqual(pgcdc.parse_change(
            "table public.member: TRUNCATE: (no-flags)"),
            {"table": "member", "op": "truncate", "row": {}})
        self.assertIsNone(pgcdc.parse_change("BEGIN 1049"))
        self.assertIsNone(pgcdc.parse_change(
            "COMMIT 1049 (at 2024-06-01 10:00:00+00)"))
        self.assertIsNone(pgcdc.parse_change("garbage"))

    def test_lsn_to_int_monotonic(self):
        a = pgcdc.lsn_to_int("0/1C5C640")
        b = pgcdc.lsn_to_int("0/1C5C768")
        self.assertLess(a, b)
        self.assertEqual(b - a, 0x128)

    def test_debezium_equivalent_shape(self):
        ev = pgcdc.debezium_equivalent(
            {"table": "member", "op": "d", "row": {"id": "M1"}},
            "0/1C5C640", "2024-06-01 10:00:00+00")
        self.assertEqual(set(ev), {"table", "op", "row", "lsn", "source_ts"})
        self.assertEqual(ev["lsn"], "0/1C5C640")
        self.assertEqual(ev["source_ts"], "2024-06-01 10:00:00+00")


class FakeSource:
    """Scripted stand-in for PGLogicalSource (no live Postgres)."""

    def __init__(self, batches: list[list[tuple[str, int, str]]],
                 tables=("member", "contribution", "fund_price")):
        self._batches = [list(b) for b in batches]
        self.tables = set(tables)
        self.slot = SLOT
        self.advanced: list[str] = []
        self.fail_flush_once = False  # crash simulation hook

    def peek(self, n):
        return self._batches.pop(0) if self._batches else []

    def advance(self, upto_lsn):
        self.advanced.append(upto_lsn)

    def confirmed_flush_lsn(self):
        return self.advanced[-1] if self.advanced else "0/0"

    def close(self):
        pass


def _batch(changes: list[str], base: int = 0x100):
    """Wrap raw test_decoding lines with fake LSNs/xids, adding BEGIN and
    COMMIT lines like the real plugin."""
    out = [("0/%X" % base, 7, "BEGIN 7")]
    for i, data in enumerate(changes, 1):
        out.append(("0/%X" % (base + i), 7, data))
    out.append(("0/%X" % (base + len(changes) + 1), 7,
                "COMMIT 7 (at 2024-06-01 10:00:00+00)"))
    return out


class SlotFakeSource:
    """Slot-faithful FakeSource: peek(n) returns at most n rows WITHOUT
    consuming; advance(lsn) consumes everything up to lsn. Models the
    real pg_logical_slot semantics the micro-batch window relies on."""

    def __init__(self, rows: list[tuple[str, int, str]],
                 tables=("member", "contribution", "fund_price")):
        self._rows = list(rows)
        self.tables = set(tables)
        self.slot = SLOT
        self.advanced: list[str] = []
        self.peeked_limits: list[int] = []

    def peek(self, n):
        self.peeked_limits.append(n)
        return self._rows[:n]

    def advance(self, upto_lsn):
        self.advanced.append(upto_lsn)
        upto = pgcdc.lsn_to_int(upto_lsn)
        self._rows = [r for r in self._rows
                      if pgcdc.lsn_to_int(r[0]) > upto]

    def confirmed_flush_lsn(self):
        return self.advanced[-1] if self.advanced else "0/0"

    def close(self):
        pass


class TestClipWindow(unittest.TestCase):
    def test_no_commit_returns_empty(self):
        rows = _batch([INSERT_LINE])[:-1]  # drop the COMMIT line
        self.assertEqual(pgcdc.clip_window(rows), [])

    def test_byte_budget_cuts_at_commit_boundary(self):
        rows = _batch([INSERT_LINE], base=0x100) + _batch(
            ["table public.member: INSERT: id[text]:'M2' pin[text]:'PIN2'"],
            base=0x200)
        # Budget that fits the first txn but not both.
        budget = sum(len(d) for _, _, d in _batch([INSERT_LINE]))
        clipped = pgcdc.clip_window(rows, budget)
        self.assertEqual([d for _, _, d in clipped],
                         [d for _, _, d in _batch([INSERT_LINE])])
        self.assertTrue(pgcdc._COMMIT_RE.match(clipped[-1][2]))

    def test_first_transaction_may_overshoot_budget(self):
        rows = _batch([INSERT_LINE,
                       "table public.member: INSERT: id[text]:'M2'"])
        clipped = pgcdc.clip_window(rows, 10)  # smaller than one line
        self.assertEqual(clipped, rows)  # whole first txn: progress


class TestMicroBatching(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="pgcdc-mb-"))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        (self.tmp / "bronze").mkdir(parents=True, exist_ok=True)

    def compacted_ids(self):
        p = (self.tmp / "bronze" / "member" / cdc.CDC_PARTITION
             / "part-cdc.parquet")
        return sorted(r["id"] for r in pq.read_table(p).to_pylist()) \
            if p.exists() else []

    def test_byte_budget_flushes_per_transaction(self):
        rows = _batch([INSERT_LINE], base=0x100) + _batch(
            ["table public.member: INSERT: id[text]:'M2' pin[text]:'PIN2'"],
            base=0x200)
        src = SlotFakeSource(rows)
        budget = sum(len(d) for _, _, d in _batch([INSERT_LINE]))
        rc = pgcdc.run_pgcdc("postgres://fake", self.tmp, slot=SLOT,
                             source=src, once=True,
                             max_batch_bytes=budget)
        self.assertEqual(rc, 0)
        # two flushes -> two advances, each at a COMMIT boundary
        self.assertEqual(src.advanced, ["0/102", "0/202"])
        self.assertEqual(self.compacted_ids(), ["M1", "M2"])

    def test_giant_transaction_grows_peek_window(self):
        changes = ["table public.member: INSERT: id[text]:'G%d'" % i
                   for i in range(9)]
        src = SlotFakeSource(_batch(changes, base=0x100))
        rc = pgcdc.run_pgcdc("postgres://fake", self.tmp, slot=SLOT,
                             source=src, once=True, batch_size=4)
        self.assertEqual(rc, 0)
        # peek limit doubled 4 -> 8 -> 16 until the COMMIT was visible
        self.assertEqual(src.peeked_limits[:3], [4, 8, 16])
        # exactly one advance, to the COMMIT of the single txn
        self.assertEqual(src.advanced, ["0/10A"])  # COMMIT lsn (base+10)
        self.assertEqual(len(self.compacted_ids()), 9)

    def test_idle_backoff_sleeps_exponentially(self):
        src = SlotFakeSource([])
        sleeps: list[float] = []
        import time as _time
        orig = pgcdc.time.sleep
        pgcdc.time.sleep = lambda s: sleeps.append(s)  # type: ignore
        try:
            pgcdc.run_pgcdc("postgres://fake", self.tmp, slot=SLOT,
                            source=src, once=False, max_batches=4,
                            poll_seconds=0.01, idle_backoff=2.0,
                            max_poll_seconds=0.05)
        finally:
            pgcdc.time.sleep = orig  # type: ignore
        self.assertEqual(sleeps, [0.01, 0.02, 0.04])
        self.assertIsInstance(_time.sleep(0), type(None))  # no real sleep


class TestPeekThenCommit(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="pgcdc-test-"))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        (self.tmp / "bronze").mkdir(parents=True, exist_ok=True)

    def compacted(self, table="member"):
        p = self.tmp / "bronze" / table / cdc.CDC_PARTITION / "part-cdc.parquet"
        return pq.read_table(p) if p.exists() else None

    def _run(self, src, **kw):
        return pgcdc.run_pgcdc("postgres://fake", self.tmp,
                               slot=SLOT, source=src, once=True, **kw)

    def test_applies_and_advances_after_flush(self):
        src = FakeSource([_batch([
            INSERT_LINE,
            "table public.member: INSERT: id[text]:'M2' pin[text]:'PIN2'",
            "table public.not_published: INSERT: id[text]:'X'",
            DELETE_LINE.replace("'C9'", "'M1'").replace(
                "contribution", "member"),
        ])])
        rc = self._run(src)
        self.assertEqual(rc, 0)
        rows = {r["id"]: r for r in self.compacted().to_pylist()}
        self.assertEqual(sorted(rows), ["M2"])  # M1 inserted then deleted
        # slot advanced to the LAST peeked LSN, exactly once, after flush
        self.assertEqual(src.advanced, ["0/105"])
        wm = json.loads(
            (self.tmp / "bronze" / "cdc_watermark.json").read_text())
        self.assertEqual(wm["tables"]["member"]["events"], 3)
        self.assertNotIn("not_published", wm["tables"])
        self.assertEqual(wm["lsn"], "0/104")  # last TABLE change line
        self.assertEqual(wm["offsets"][f"pgcdc/{SLOT}"]["0"],
                         pgcdc.lsn_to_int("0/104") + 1)

    def test_no_slot_advance_replays_and_converges(self):
        changes = _batch([
            INSERT_LINE,
            "table public.member: INSERT: id[text]:'M2' pin[text]:'PIN2'",
        ])
        # crash window: flush happens, slot does NOT advance
        src = FakeSource([changes])
        self._run(src, no_slot_advance=True)
        self.assertEqual(src.advanced, [])
        first = self.compacted().to_pylist()
        # restart: the same window is still on the slot and replays
        src2 = FakeSource([changes])
        self._run(src2)
        self.assertEqual(src2.advanced, ["0/103"])
        replayed = self.compacted().to_pylist()
        self.assertEqual(first, replayed)  # idempotent convergence
        self.assertEqual(sorted(r["id"] for r in replayed), ["M1", "M2"])

    def test_resume_from_slot_with_zero_loss(self):
        # run 1 drains batch A; run 2 (new source handle = process restart,
        # slot persisted server-side) sees only the later batch B.
        src = FakeSource([_batch([INSERT_LINE], base=0x100)])
        self._run(src)
        src2 = FakeSource([_batch([
            "table public.member: INSERT: id[text]:'M2' pin[text]:'PIN2'",
        ], base=0x200)])
        self._run(src2)
        rows = {r["id"] for r in self.compacted().to_pylist()}
        self.assertEqual(rows, {"M1", "M2"})
        self.assertEqual(src2.advanced, ["0/202"])

    def test_truncate_warns_and_advances(self):
        src = FakeSource([_batch([
            "table public.member: TRUNCATE: (no-flags)",
            INSERT_LINE,
        ])])
        with self.assertLogs("analytics.pgcdc", level="WARNING") as logs:
            self._run(src)
        self.assertTrue(any("TRUNCATE" in m for m in logs.output))
        self.assertEqual(self.compacted().num_rows, 1)
        self.assertEqual(src.advanced, ["0/103"])

    def test_empty_slot_is_noop(self):
        src = FakeSource([])
        self._run(src)
        self.assertIsNone(self.compacted())
        self.assertFalse((self.tmp / "bronze" / "cdc_watermark.json").exists())


if __name__ == "__main__":
    unittest.main()

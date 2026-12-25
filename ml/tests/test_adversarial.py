"""End-to-end tests for the adversarial harness (evasion + poison guard).

CPU-only, no network, no PG. Uses a tiny trained champion in a temp
registry plus a deterministic fake scorer for mutation-logic assertions.
"""
import json
import tempfile
import unittest
from pathlib import Path

import numpy as np

from pfa_ml import adversarial as adv
from pfa_ml import synthgen
from pfa_ml.features import encode_tabular, encode_sequence
from pfa_ml.registry import Registry
from pfa_ml.train import load_samples, run_training


def _dataset(tmp: Path, members=300, months=8, seed=11):
    g = synthgen.Generator(seed=seed, n_members=members, n_months=months)
    g.run(tmp)
    return tmp


class TestMutations(unittest.TestCase):
    """Deterministic mutation logic against a fake amount-driven scorer."""

    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        _dataset(self.tmp)
        _, _, self.samples = load_samples(self.tmp)

        class FakeScorer:
            """Scores high iff log-amount is large — evasion by shrinking
            amounts must succeed, geo/channel changes must not."""

            def score(self, tab, seq, emb):
                return float(min(max((tab[0] * 12 - 9.0) / 4, 0.0), 1.0))

        self.model = FakeScorer()

    def test_amount_scale_evasion(self):
        fraud = [s for s in self.samples
                 if s[0].get("is_fraud") and s[0]["amount_kobo"] > 0]
        self.assertTrue(fraud)
        threshold = 0.5
        evaded = 0
        for txn, hist in fraud:
            (t2, h2), = adv.mut_amount_scale(txn, hist, __import__("random").Random(0))
            before = self.model.score(*_enc(txn, hist))
            after = self.model.score(*_enc(t2, h2))
            self.assertLessEqual(after, before)
            if after < threshold <= before:
                evaded += 1
        self.assertGreater(evaded, 0)

    def test_split_sums_to_original(self):
        import random
        txn, hist = next(s for s in self.samples
                         if s[0].get("is_fraud")
                         and s[0]["amount_kobo"] > 1000)
        parts = adv.mut_amount_split(txn, hist, random.Random(1))
        self.assertGreaterEqual(len(parts), 2)
        total = sum(p[0]["amount_kobo"] for p in parts)
        self.assertEqual(total, txn["amount_kobo"])  # integer kobo preserved
        for p, _ in parts:
            self.assertIsInstance(p["amount_kobo"], int)

    def test_geo_mask_removes_novelty(self):
        txn = {"txn_id": "t", "member_id": "m", "kind": "withdrawal",
               "amount_kobo": 500000, "channel": "mobile", "state": "KN",
               "day": 100, "minute_of_day": 700, "device_id": "d1"}
        hist = [{"txn_id": f"h{i}", "member_id": "m", "kind": "contribution",
                 "amount_kobo": 100000, "channel": "web", "state": "LA",
                 "day": i, "minute_of_day": 600, "device_id": "d1"}
                for i in range(5)]
        (t2, _), = adv.mut_geo_mask(txn, hist, __import__("random").Random(0))
        self.assertEqual(t2["state"], "LA")
        v = encode_tabular(t2, hist)
        self.assertEqual(v[5], 0.0)  # novel_state cleared

    def test_throttle_escapes_velocity_window(self):
        hist = [{"txn_id": f"h{i}", "member_id": "m", "kind": "withdrawal",
                 "amount_kobo": 100000, "channel": "mobile", "state": "LA",
                 "day": 10, "minute_of_day": 500 + i, "device_id": "d1"}
                for i in range(3)]
        txn = {"txn_id": "t", "member_id": "m", "kind": "withdrawal",
               "amount_kobo": 100000, "channel": "mobile", "state": "LA",
               "day": 10, "minute_of_day": 505, "device_id": "d1"}
        v_before = encode_tabular(txn, hist)
        self.assertGreater(v_before[3], 0.0)  # velocity present
        (t2, _), = adv.mut_throttle(txn, hist, __import__("random").Random(0))
        v_after = encode_tabular(t2, hist)
        self.assertEqual(v_after[3], 0.0)  # velocity zeroed


def _enc(txn, hist):
    return (encode_tabular(txn, hist), encode_sequence(hist),
            np.zeros(32, np.float32))


class TestPoisonGuard(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        _dataset(self.tmp)
        _, _, self.samples = load_samples(self.tmp)
        # interleaved: both halves share the same distribution
        self.ref = self.samples[::2]
        self.new = self.samples[1::2]

    def test_accepts_clean_batch(self):
        # interleaved split keeps both halves distributionally similar
        ref = self.samples[::2]
        new = self.samples[1::2]
        res = adv.poisoning_guard(new, ref)
        self.assertTrue(res["accepted"], res["reasons"])
        self.assertIn("label_rate", res["checks"])
        self.assertIn("feature_psi", res["checks"])

    def test_rejects_empty(self):
        res = adv.poisoning_guard([], self.ref)
        self.assertFalse(res["accepted"])

    def test_rejects_label_flood(self):
        poisoned = [(dict(t, is_fraud=1), h) for t, h in self.new]
        res = adv.poisoning_guard(poisoned, self.ref)
        self.assertFalse(res["accepted"])
        self.assertTrue(any("label rate" in r for r in res["reasons"]))

    def test_rejects_duplicates(self):
        poisoned = self.new[:20] + [self.new[0]] * (len(self.new) // 2)
        res = adv.poisoning_guard(poisoned)
        self.assertFalse(res["accepted"])
        self.assertTrue(any("duplicate" in r for r in res["reasons"]))

    def test_rejects_conflicts(self):
        poisoned = list(self.new)
        conflicts = [(dict(t, is_fraud=1 - int(t.get("is_fraud", 0))), h)
                     for t, h in self.new[:60]]
        poisoned.extend(conflicts)
        res = adv.poisoning_guard(poisoned)
        self.assertFalse(res["accepted"])
        self.assertTrue(any("conflict" in r for r in res["reasons"]))

    def test_rejects_distribution_shift(self):
        shifted = [(dict(t, amount_kobo=t["amount_kobo"] * 1000), h)
                   for t, h in self.new]
        res = adv.poisoning_guard(shifted, self.ref)
        self.assertFalse(res["accepted"])
        self.assertTrue(any("PSI" in r for r in res["reasons"]))

    def test_fail_closed_on_garbage(self):
        res = adv.poisoning_guard([({"bogus": 1}, [])])
        self.assertFalse(res["accepted"])
        self.assertTrue(any("internal error" in r for r in res["reasons"]))


class TestEvasionEndToEnd(unittest.TestCase):
    """Tiny trained champion -> evasion suite + report, via temp registry."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = Path(tempfile.mkdtemp())
        data = cls.tmp / "data"
        g = synthgen.Generator(seed=3, n_members=500, n_months=10,
                               fraud_rate=0.05)
        g.run(data)
        cls.reg = Registry(root=cls.tmp / "reg")
        out = run_training(data, epochs=3, verbose=False, registry=cls.reg)
        cls.reg.promote("fraudfusion", out["version"], "champion")
        _, _, cls.samples = load_samples(data)

    def test_load_champion_model(self):
        model, threshold, meta, version = adv.load_champion_model(self.reg)
        self.assertIsNotNone(model)
        self.assertEqual(version, "fraudfusion:v1")
        self.assertGreater(threshold, 0.0)
        self.assertLess(threshold, 1.0)

    def test_evasion_suite_structure(self):
        model, threshold, _, _ = adv.load_champion_model(self.reg)
        res = adv.evasion_suite(model, threshold, self.samples, seed=1)
        for arch in adv.ARCHETYPES:
            self.assertIn(arch, res)
            self.assertGreater(res[arch]["samples"], 0)
            for name, m in res[arch]["mutations"].items():
                self.assertGreaterEqual(m["evasion_rate"], 0.0)
                self.assertLessEqual(m["evasion_rate"], 1.0)
        self.assertIn("overall", res)

    def test_evasion_counting_deterministic(self):
        """Plumbing: a stub model that flags only untouched samples must
        yield 100% evasion for every mutation (mutations are applied and
        scoring respects the threshold)."""
        flagged = set()
        for txn, hist in self.samples:
            if txn.get("is_fraud"):
                flagged.add((encode_tabular(txn, hist).tobytes(),
                             encode_sequence(hist).tobytes()))

        class Stub:
            def score(self, tab, seq, emb):
                key = (np.asarray(tab).tobytes(),
                       np.asarray(seq).tobytes())
                return 0.99 if key in flagged else 0.0

        res = adv.evasion_suite(Stub(), 0.5, self.samples, seed=7)
        for arch in adv.ARCHETYPES:
            for name, m in res[arch]["mutations"].items():
                self.assertGreaterEqual(m["evasion_rate"], 0.0)
                self.assertLessEqual(m["evasion_rate"], 1.0)
        # every archetype has at least one mutation guaranteed to change
        # the scored features (split/throttle/jitter/flip), so the best
        # per-archetype rate must be 1.0 against this stub
        for arch in adv.ARCHETYPES:
            self.assertEqual(res[arch]["best_evasion_rate"], 1.0, arch)
        self.assertEqual(res["overall"]["best_evasion_rate"], 1.0)

    def test_per_archetype_recall(self):
        model, threshold, _, _ = adv.load_champion_model(self.reg)
        rec = adv.per_archetype_recall(model, threshold, self.samples)
        self.assertEqual(set(rec), set(adv.ARCHETYPES))
        for arch, r in rec.items():
            self.assertGreater(r["support"], 0)
            self.assertGreaterEqual(r["recall"], 0.0)
            self.assertLessEqual(r["recall"], 1.0)

    def test_report_writer_atomic_and_loadable(self):
        out = self.tmp / "reports" / "adversarial_report.json"
        rep = adv.run_evasion_report(registry=self.reg, out=out,
                                     members=200, months=6, seed=5)
        self.assertTrue(out.exists())
        on_disk = json.loads(out.read_text())
        self.assertEqual(on_disk["model"], "fraudfusion:v1")
        self.assertFalse(on_disk["degraded"])
        self.assertIn("evasion", on_disk)
        self.assertIn("per_archetype_recall", on_disk)
        self.assertIn("overall", on_disk["evasion"])
        self.assertFalse((out.parent / (out.name + ".tmp")).exists())
        self.assertEqual(rep["model"], "fraudfusion:v1")

    def test_report_degraded_without_champion(self):
        empty_reg = Registry(root=self.tmp / "empty-reg")
        out = self.tmp / "degraded_report.json"
        rep = adv.run_evasion_report(registry=empty_reg, out=out,
                                     members=100, months=4, seed=1)
        self.assertTrue(rep["degraded"])
        self.assertIsNone(rep["model"])
        self.assertTrue(out.exists())  # report still written (fail-closed)


if __name__ == "__main__":
    unittest.main()

"""Wave 20 tests: dormancy-shape features (A1 vs H2c), generator realism
bounds, encoder hash stability, and promotion-gate regression behavior.

CPU-only, no network, no PG.
"""
import hashlib
import inspect
import json
import tempfile
import unittest
from pathlib import Path

import numpy as np
import torch

from pfa_ml import synthgen
from pfa_ml.continuous import archetype_gate, _champion_window_scores
from pfa_ml.features import (TABULAR_DIM, encode_sequence, encode_tabular,
                             feature_version_hash)
from pfa_ml.models.fraud_fusion import FraudFusion
from pfa_ml.registry import Registry
from pfa_ml.train import load_samples

# Wave 20 tabular feature indices (append-only after the frozen 0..19)
IDX_DAYS_SINCE_CONTRIB = 20
IDX_CONTRIB_CV = 21
IDX_DORM_X_AMT = 22
IDX_PRIOR_MAX_RATIO = 23
IDX_CHANNEL_CONSIST = 24
IDX_BC_PROX = 25
IDX_ACCT_AGE = 26


def _hist_txn(day, kind="contribution", amount=100_000, channel="web",
              device="d1", minute=600):
    return {"txn_id": f"h-{day}-{kind}-{amount}", "member_id": "m",
            "kind": kind, "amount_kobo": amount, "channel": channel,
            "state": "LA", "day": day, "minute_of_day": minute,
            "device_id": device, "is_fraud": 0, "archetype": ""}


class TestDormancyFeatures(unittest.TestCase):
    def setUp(self):
        self.txn = {"txn_id": "t", "member_id": "m", "kind": "withdrawal",
                    "amount_kobo": 50_000_000, "channel": "ussd",
                    "state": "LA", "day": 400, "minute_of_day": 30,
                    "device_id": "d1"}

    def test_dim_and_indices_present(self):
        self.assertEqual(TABULAR_DIM, 27)
        v = encode_tabular(self.txn, [_hist_txn(d) for d in range(10)])
        self.assertEqual(v.shape, (27,))
        # hand-verifiable values at the documented indices
        self.assertAlmostEqual(v[IDX_DAYS_SINCE_CONTRIB],
                               min(400 - 9, 365) / 365.0, places=5)
        self.assertEqual(v[IDX_CHANNEL_CONSIST], 0.0)  # ussd unseen
        self.assertEqual(v[IDX_BC_PROX], 1.0)          # no ben change
        self.assertAlmostEqual(v[IDX_ACCT_AGE], min(400, 720) / 720.0,
                               places=5)

    def test_contrib_cv_regular_vs_irregular(self):
        regular = [_hist_txn(d) for d in range(0, 300, 30)]  # monthly
        jitter = [_hist_txn(d) for d in (0, 30, 95, 118, 200)]
        v_reg = encode_tabular(self.txn, regular)
        v_irr = encode_tabular(self.txn, jitter)
        self.assertLess(v_reg[IDX_CONTRIB_CV], 0.15)
        self.assertGreater(v_irr[IDX_CONTRIB_CV],
                           v_reg[IDX_CONTRIB_CV] + 0.1)
        # insufficient history -> neutral 0.0
        v_few = encode_tabular(self.txn, [_hist_txn(0)])
        self.assertEqual(v_few[IDX_CONTRIB_CV], 0.0)

    def test_prior_max_ratio_and_interaction(self):
        hist = [_hist_txn(d, amount=100_000) for d in range(10)]
        big = dict(self.txn, amount_kobo=50_000_000)
        v = encode_tabular(big, hist)
        # prior max (1000) << current (500_000 naira) -> ratio ~0.002
        self.assertLess(v[IDX_PRIOR_MAX_RATIO], 0.01)
        self.assertGreater(v[IDX_DORM_X_AMT], 0.0)
        # a second draw after an equal first draw -> ratio 1.0
        hist2 = hist + [_hist_txn(390, kind="withdrawal",
                                  amount=50_000_000)]
        v2 = encode_tabular(dict(big, day=395), hist2)
        self.assertEqual(v2[IDX_PRIOR_MAX_RATIO], 1.0)

    def test_beneficiary_change_proximity(self):
        hist = [_hist_txn(d) for d in range(10)]
        hist.append(_hist_txn(390, kind="beneficiary_change", amount=0))
        v = encode_tabular(self.txn, hist)
        self.assertAlmostEqual(v[IDX_BC_PROX], 10 / 90.0, places=5)
        # distant changes saturate toward 1.0
        hist_far = [_hist_txn(d) for d in range(10)]
        hist_far.append(_hist_txn(100, kind="beneficiary_change",
                                  amount=0))
        v_far = encode_tabular(self.txn, hist_far)
        self.assertEqual(v_far[IDX_BC_PROX], 1.0)

    def test_prefix_frozen_first_20_unchanged(self):
        """Indices 0..19 are frozen: recompute them independently and
        compare (regression guard for the append-only contract)."""
        hist = [_hist_txn(d, amount=100_000 + d) for d in range(10)]
        v = encode_tabular(self.txn, hist)
        amts = [(100_000 + d) / 100.0 for d in range(10)]
        avg = float(np.mean(amts))
        ratio = 500_000.0 / avg
        self.assertAlmostEqual(float(v[0]),
                               np.log1p(500_000.0) / 12.0, places=5)
        self.assertAlmostEqual(float(v[1]), ratio / 10.0, places=5)
        self.assertAlmostEqual(float(v[2]), min(400 - 9, 365) / 365.0,
                               places=5)
        self.assertEqual(float(v[4]), 0.0)   # device d1 seen
        self.assertEqual(float(v[5]), 0.0)   # state LA seen
        self.assertAlmostEqual(float(v[8]), 10 / 100.0, places=6)
        self.assertAlmostEqual(float(v[9]),
                               np.log1p(avg) / 12.0, places=5)
        # ussd one-hot at idx 10, withdrawal one-hot at idx 16
        self.assertEqual(float(v[10]), 1.0)
        self.assertEqual(float(v[16]), 1.0)

    def test_no_label_leakage(self):
        """Features must be computable at inference time from data
        available at scoring: stripping/flipping ground-truth metadata
        (is_fraud, archetype, hn_kind) must not change any encoding."""
        hist = [_hist_txn(d) for d in range(30)]
        base_tab = encode_tabular(self.txn, hist)
        base_seq = encode_sequence(hist)
        variants = [
            (dict(self.txn, is_fraud=1, archetype="A1", hn_kind="H2c"),
             [dict(h, is_fraud=1, archetype="A1") for h in hist]),
            ({k: v for k, v in self.txn.items() if k not in
              ("is_fraud", "archetype")},
             [{k: v for k, v in h.items() if k not in
               ("is_fraud", "archetype", "hn_kind")} for h in hist]),
        ]
        for txn_v, hist_v in variants:
            np.testing.assert_array_equal(encode_tabular(txn_v, hist_v),
                                          base_tab)
            np.testing.assert_array_equal(encode_sequence(hist_v),
                                          base_seq)

    def test_feature_hash_stable_and_source_linked(self):
        """train == serve hash stability: the hash is a pure function of
        the encoder source + dims, deterministic across calls, and it
        MUST differ from the pre-Wave-20 recorded hash (v3 meta) — the
        bump is automatic because the encoder source changed."""
        h1 = feature_version_hash()
        h2 = feature_version_hash()
        self.assertEqual(h1, h2)
        self.assertEqual(len(h1), 12)
        int(h1, 16)  # hex
        # source-linked: recompute independently and compare
        from pfa_ml import features as F
        src = json.dumps({"v": F.FEATURE_VERSION, "tab": F.TABULAR_DIM,
                          "seq": [F.SEQ_LEN, F.SEQ_DIM],
                          "tab_src": inspect.getsource(F.encode_tabular),
                          "seq_src": inspect.getsource(F.encode_sequence)},
                         sort_keys=True)
        self.assertEqual(
            h1, hashlib.sha256(src.encode()).hexdigest()[:12])
        v3_meta_p = (Path(__file__).resolve().parent.parent
                     / "models" / "fraudfusion" / "v3" / "meta.json")
        if v3_meta_p.exists():
            recorded = json.loads(v3_meta_p.read_text())[
                "feature_version"]
            self.assertNotEqual(h1, recorded,
                                "hash must auto-bump after the Wave 20 "
                                "encoder change (v3 recorded the old one)")


class TestGeneratorBands(unittest.TestCase):
    """Generator realism bounds: A1 vs H2c must be separated by ground
    truth but NOT trivially (target A1 recall band 0.55-0.80 downstream,
    asserted here as distribution bands, not a point)."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = Path(tempfile.mkdtemp())
        g = synthgen.Generator(seed=123)
        cls.manifest = g.run(cls.tmp)
        _, _, cls.samples = load_samples(cls.tmp)
        cls.a1_w = [(t, h) for t, h in cls.samples
                    if t.get("is_fraud") and t.get("archetype") == "A1"
                    and t["kind"] == "withdrawal"]
        cls.a1_bc = [t for t, h in cls.samples
                     if t.get("is_fraud") and t.get("archetype") == "A1"
                     and t["kind"] == "beneficiary_change"]
        cls.h2c = [(t, h) for t, h in cls.samples
                   if not t.get("is_fraud") and t.get("hn_kind") == "H2c"
                   and t["kind"] == "withdrawal"]
        cls.h2c_bc = [t for t, h in cls.samples
                      if not t.get("is_fraud")
                      and t.get("hn_kind") == "H2c"
                      and t["kind"] == "beneficiary_change"]

    def test_a1_episodes_carry_beneficiary_change_in_band(self):
        frac = len(self.a1_bc) / len(self.a1_w)
        # design ~0.65; assert the BAND, not the point, so seed jitter
        # cannot flip the test while trivial (0 or 1) rates fail it
        self.assertGreaterEqual(frac, 0.40)
        self.assertLessEqual(frac, 0.90)

    def test_h2c_beneficiary_change_overlap(self):
        # H2c has 2 withdrawals per episode
        frac = len(self.h2c_bc) / (len(self.h2c) / 2)
        self.assertGreater(frac, 0.0)   # overlap exists
        self.assertLess(frac, 0.35)     # but rarer than A1

    def test_amount_distributions_overlap(self):
        a1_amts = np.array([t["amount_kobo"] for t, _ in self.a1_w])
        h2c_amts = np.array([t["amount_kobo"] for t, _ in self.h2c])
        # not separable by amount alone: the ranges interleave
        self.assertLess(a1_amts.min(), np.median(h2c_amts))
        self.assertGreater(h2c_amts.max(), np.median(a1_amts))

    def test_h2c_staged_second_draw_smaller(self):
        # ground truth: H2c drains are staged — every member's two H2c
        # withdrawals must differ (second is a fraction of the first),
        # unlike A1's single maximal event
        by_member = {}
        for t, _ in self.h2c:
            by_member.setdefault(t["member_id"], []).append(
                t["amount_kobo"])
        pairs = [sorted(v, reverse=True) for v in by_member.values()
                 if len(v) == 2]
        self.assertTrue(pairs)
        for big, small in pairs:
            self.assertLessEqual(small, 0.61 * big)

    def test_single_features_not_trivially_separable(self):
        """Band assertion: each Wave-20 feature alone must carry signal
        but NONE may separate A1 from H2c near-perfectly — otherwise the
        generator made them trivially separable (recall -> 1.0)."""
        A = np.stack([encode_tabular(t, h) for t, h in self.a1_w])
        H = np.stack([encode_tabular(t, h) for t, h in self.h2c])
        y = np.concatenate([np.ones(len(A)), np.zeros(len(H))])
        best = 0.0
        for idx in range(20, 27):
            s = np.concatenate([A[:, idx], H[:, idx]])
            order = np.argsort(s)
            ranks = np.empty_like(order, dtype=np.float64)
            ranks[order] = np.arange(1, len(s) + 1)
            n_pos = len(A)
            aucv = ((ranks[:n_pos].sum() - n_pos * (n_pos + 1) / 2)
                    / (n_pos * len(H)))
            sep = abs(aucv - 0.5)
            self.assertLess(sep, 0.45,
                            f"feature {idx} separates A1/H2c too cleanly "
                            f"(|AUC-0.5|={sep:.3f}) — trivially separable")
            best = max(best, sep)
        self.assertGreater(best, 0.10,
                           "no Wave-20 feature carries any A1/H2c signal")

    def test_hn_kind_ground_truth_recorded(self):
        self.assertIn("hard_negative_by_kind", self.manifest)
        self.assertGreater(
            self.manifest["hard_negative_by_kind"].get("H2c", 0), 0)
        self.assertLessEqual(self.manifest["fraud_txn_rate"], 0.05)


class TestGateRegression(unittest.TestCase):
    def _stats(self, recall, support):
        from pfa_ml.train import wilson_interval
        hits = int(round(recall * support))
        lo, hi = wilson_interval(hits, support)
        return {"support": support, "recall": round(hits / support, 4),
                "wilson95": [round(lo, 4), round(hi, 4)]}

    def test_gate_blocks_archetype_regression(self):
        champ = {a: self._stats(r, 30) for a, r in
                 (("A1", 0.60), ("A2", 0.95))}
        chall = {"A1": self._stats(0.20, 30),   # collapses
                 "A2": self._stats(0.97, 30)}
        res = archetype_gate(chall, champ, max_regression=0.10)
        self.assertFalse(res["ok"])
        self.assertEqual(res["regressions"], ["A1"])
        self.assertIn("A1", res["compared"])

    def test_gate_passes_within_band(self):
        champ = {a: self._stats(r, 30) for a, r in
                 (("A1", 0.60), ("A2", 0.95))}
        chall = {"A1": self._stats(0.63, 30),   # small improvement
                 "A2": self._stats(0.93, 30)}   # tiny wobble inside band
        res = archetype_gate(chall, champ, max_regression=0.10)
        self.assertTrue(res["ok"], res)

    def test_gate_skips_one_sided_support(self):
        champ = {"A1": self._stats(0.60, 30)}
        chall = {"A5": self._stats(0.10, 30)}
        res = archetype_gate(chall, champ)
        self.assertTrue(res["ok"])  # nothing honestly comparable


class TestChampionPrefixScoring(unittest.TestCase):
    """Older champions (narrower feature space) must stay loadable and
    scorable on a prefix view of newer, wider validation windows."""

    def test_from_state_dict_infers_tab_dim(self):
        old = FraudFusion(tab_dim=20)
        state = {k: v.clone() for k, v in old.state_dict().items()}
        loaded = FraudFusion.from_state_dict(state)
        self.assertEqual(loaded.tab_dim, 20)
        tab = torch.randn(3, 27)[:, :20]
        seq = torch.randn(3, 16, 8)
        emb = torch.randn(3, 32)
        p = loaded(tab, seq, emb)
        self.assertEqual(p.shape, (3,))

    def test_champion_window_scores_mixed_dims(self):
        tmp = Path(tempfile.mkdtemp())
        reg = Registry(root=tmp / "reg")
        # register a fake "old" champion trained on the 20-dim encoder
        art = tmp / "art"
        art.mkdir()
        old = FraudFusion(tab_dim=20)
        torch.save(old.state_dict(), art / "fraudfusion.pt")
        (art / "meta.json").write_text(json.dumps({"threshold": 0.5}))
        version = reg.register("fraudfusion", art, {"chosen_threshold": 0.5})
        reg.promote("fraudfusion", version, "champion")
        champ = reg.get("fraudfusion", "champion")
        val = {"tab": np.random.rand(25, 27).astype(np.float32),
               "seq": np.random.rand(25, 16, 8).astype(np.float32),
               "emb": np.random.rand(25, 32).astype(np.float32),
               "y": np.array([0, 1] * 12 + [0])}
        a, probs, thr = _champion_window_scores(champ, val)
        self.assertEqual(probs.shape, (25,))
        self.assertGreaterEqual(a, 0.0)
        self.assertLessEqual(a, 1.0)
        self.assertEqual(thr, 0.5)


if __name__ == "__main__":
    unittest.main()

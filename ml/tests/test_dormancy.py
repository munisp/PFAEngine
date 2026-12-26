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
# Wave 21 burst-shape feature indices (append-only after Wave 20)
IDX_VEL_24H = 27
IDX_CHAN_DIV = 28
IDX_DEV_DIV = 29
IDX_STATE_MOVE = 30
WAVE21_TABULAR_DIM = 31
# Wave 24 device-familiarity feature indices (append-only after Wave 21)
IDX_DEVICE_TENURE = 31
IDX_FAMILIAR_DEV_RECENT_BC = 32
WAVE24_TABULAR_DIM = 33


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
        self.assertEqual(TABULAR_DIM, WAVE24_TABULAR_DIM)
        v = encode_tabular(self.txn, [_hist_txn(d) for d in range(10)])
        self.assertEqual(v.shape, (WAVE24_TABULAR_DIM,))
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
        v4_meta_p = (Path(__file__).resolve().parent.parent
                     / "models" / "fraudfusion" / "v4" / "meta.json")
        if v4_meta_p.exists():
            recorded4 = json.loads(v4_meta_p.read_text())[
                "feature_version"]
            self.assertNotEqual(h1, recorded4,
                                "hash must auto-bump after the Wave 21 "
                                "encoder change (v4 recorded the "
                                "Wave-20 one)")
        v5_meta_p = (Path(__file__).resolve().parent.parent
                     / "models" / "fraudfusion" / "v5" / "meta.json")
        if v5_meta_p.exists():
            recorded5 = json.loads(v5_meta_p.read_text())[
                "feature_version"]
            self.assertNotEqual(h1, recorded5,
                                "hash must auto-bump after the Wave 24 "
                                "encoder change (v5 recorded the "
                                "Wave-21 one)")


class TestWave21BurstFeatures(unittest.TestCase):
    """Wave 21 burst-shape features (idx 27..30): hand-verifiable values,
    throttle-attack robustness, and the append-only invariant vs the
    Wave-20 encoder output."""

    def setUp(self):
        self.txn = {"txn_id": "t", "member_id": "m", "kind": "withdrawal",
                    "amount_kobo": 30_000_00, "channel": "web",
                    "state": "LA", "day": 400, "minute_of_day": 600,
                    "device_id": "d1"}

    def test_velocity_24h_cross_day_throttle_robust(self):
        """The A2 throttle attack pushes the txn +1 day: the 60-minute
        window (idx 3) zeroes out but the trailing-24h window (idx 27)
        still sees yesterday's burst."""
        burst = [_hist_txn(399, kind="transfer", minute=500 + i * 5,
                           device="d1")
                 for i in range(5)]
        throttled = dict(self.txn, day=400, minute_of_day=300)
        v = encode_tabular(throttled, burst)
        self.assertEqual(v[3], 0.0)           # 60-min velocity evaded
        self.assertAlmostEqual(v[IDX_VEL_24H], 5 / 12.0, places=5)
        # unthrottled (same day as the burst, within the hour): both
        # windows fire
        v2 = encode_tabular(dict(self.txn, day=399, minute_of_day=530),
                            burst)
        self.assertGreater(v2[3], 0.0)
        self.assertAlmostEqual(v2[IDX_VEL_24H], 5 / 12.0, places=5)
        # bursts older than 24h fall out of the window entirely
        old = [_hist_txn(398, minute=100, device="d1")]
        v3 = encode_tabular(self.txn, old)
        self.assertEqual(v3[IDX_VEL_24H], 0.0)

    def test_channel_and_device_diversity(self):
        hist = [
            _hist_txn(400, channel="mobile", device="d1", minute=590),
            _hist_txn(400, channel="ussd", device="d2", minute=595),
        ]
        # current txn: channel web, device d3 -> 3 channels, 3 devices
        txn = dict(self.txn, device_id="d3")
        v = encode_tabular(txn, hist)
        self.assertAlmostEqual(v[IDX_CHAN_DIV], 3 / 3.0, places=5)
        self.assertAlmostEqual(v[IDX_DEV_DIV], 2 / 2.0, places=5)  # capped
        # single-channel single-device burst -> 1/3 and 1/2
        same = [_hist_txn(400, channel="web", device="d3",
                          minute=590 + i) for i in range(3)]
        v2 = encode_tabular(txn, same)
        self.assertAlmostEqual(v2[IDX_CHAN_DIV], 1 / 3.0, places=5)
        self.assertAlmostEqual(v2[IDX_DEV_DIV], 1 / 2.0, places=5)
        # no history: the current txn alone defines the window
        v3 = encode_tabular(txn, [])
        self.assertAlmostEqual(v3[IDX_CHAN_DIV], 1 / 3.0, places=5)
        self.assertAlmostEqual(v3[IDX_DEV_DIV], 1 / 2.0, places=5)

    def test_rapid_state_move(self):
        near = [_hist_txn(400, minute=400)]           # 200 min earlier
        near[0]["state"] = "KN"
        v = encode_tabular(self.txn, near)
        self.assertEqual(v[IDX_STATE_MOVE], 1.0)
        far = [_hist_txn(399, minute=100)]            # > 6h away
        far[0]["state"] = "KN"
        v2 = encode_tabular(self.txn, far)
        self.assertEqual(v2[IDX_STATE_MOVE], 0.0)
        same = [_hist_txn(400, minute=400)]           # same state
        v3 = encode_tabular(self.txn, same)
        self.assertEqual(v3[IDX_STATE_MOVE], 0.0)

    def test_append_only_invariant_wave20_prefix_unchanged(self):
        """Indices 0..26 must be bit-identical to the Wave-20 encoder
        output for arbitrary inputs — recompute the Wave-20 features
        independently and compare (regression guard)."""
        hist = [_hist_txn(d, amount=100_000 + 7 * d,
                          channel=["web", "mobile", "branch"][d % 3],
                          device=f"d{d % 2}", minute=600)
                for d in range(0, 400, 40)]
        hist.append(_hist_txn(395, kind="beneficiary_change", amount=0))
        v = encode_tabular(self.txn, hist)
        self.assertEqual(v.shape[0], WAVE24_TABULAR_DIM)
        amts = [(100_000 + 7 * d) / 100.0 for d in range(0, 400, 40)]
        prior_max = max(amts)
        amount = self.txn["amount_kobo"] / 100.0
        # idx 20: days since last contribution (last hist txn day 395
        # is the beneficiary_change; last contribution day 360)
        self.assertAlmostEqual(v[20], min(400 - 360, 365) / 365.0,
                               places=5)
        # idx 23: prior-max / current ratio
        self.assertAlmostEqual(v[23], min(prior_max / amount, 1.0),
                               places=5)
        # idx 24: web appears in history -> 1.0
        self.assertEqual(v[24], 1.0)
        # idx 25: beneficiary change 5 days ago
        self.assertAlmostEqual(v[25], 5 / 90.0, places=5)
        # idx 26: account age from first txn day 0
        self.assertAlmostEqual(v[26], min(400, 720) / 720.0, places=5)


class TestWave24DeviceFeatures(unittest.TestCase):
    """Wave 24 device-familiarity features (idx 31..32): hand-verifiable
    values, the same-day H9 exclusion rule, and the append-only invariant
    vs the Wave-21 encoder output."""

    def setUp(self):
        self.txn = {"txn_id": "t", "member_id": "m", "kind": "withdrawal",
                    "amount_kobo": 30_000_00, "channel": "web",
                    "state": "LA", "day": 400, "minute_of_day": 260,
                    "device_id": "d1"}

    def test_device_tenure_hand_verified(self):
        # device first seen 100 days before the txn (days 300..380)
        hist = [_hist_txn(d, device="d1") for d in range(300, 400, 20)]
        v = encode_tabular(self.txn, hist)
        self.assertAlmostEqual(v[IDX_DEVICE_TENURE], 100 / 180.0, places=5)
        # tenure saturates at the 180-day cap
        v2 = encode_tabular(dict(self.txn, day=10_000), hist)
        self.assertEqual(v2[IDX_DEVICE_TENURE], 1.0)
        # novel device -> 0.0
        v3 = encode_tabular(dict(self.txn, device_id="d-new"), hist)
        self.assertEqual(v3[IDX_DEVICE_TENURE], 0.0)
        # device first seen TODAY (H9's same-day "new" device, seen via
        # its own same-day beneficiary_change) -> 0.0, not 1/180
        same_day = [_hist_txn(400, kind="beneficiary_change", amount=0,
                              device="d-new", minute=200)]
        v4 = encode_tabular(dict(self.txn, device_id="d-new"), same_day)
        self.assertEqual(v4[IDX_DEVICE_TENURE], 0.0)

    def test_familiar_dev_recent_bc_signature(self):
        """The A5-on-own-device takeover signature: withdrawal on a
        long-tenured device with a beneficiary_change inside the
        trailing 24h."""
        hist = [_hist_txn(d, device="d1") for d in range(0, 400, 40)]
        hist.append(_hist_txn(400, kind="beneficiary_change", amount=0,
                              device="d1", minute=200))
        v = encode_tabular(self.txn, hist)
        self.assertEqual(v[IDX_FAMILIAR_DEV_RECENT_BC], 1.0)
        # H9 shape: beneficiary_change 60 min ago but the device was
        # first seen TODAY -> NOT familiar -> 0.0 (the same-day rule)
        h9_hist = [_hist_txn(d, device="d-old") for d in range(0, 400, 40)]
        h9_hist.append(_hist_txn(400, kind="beneficiary_change", amount=0,
                                 device="d-new", minute=200))
        v_h9 = encode_tabular(dict(self.txn, device_id="d-new"), h9_hist)
        self.assertEqual(v_h9[IDX_FAMILIAR_DEV_RECENT_BC], 0.0)
        # familiar device but the change is 2 days out (H2c's distant
        # 15-80 day tidy-up is even further) -> 0.0
        far_hist = [_hist_txn(d, device="d1") for d in range(0, 400, 40)]
        far_hist.append(_hist_txn(398, kind="beneficiary_change",
                                  amount=0, device="d1", minute=200))
        v_far = encode_tabular(self.txn, far_hist)
        self.assertEqual(v_far[IDX_FAMILIAR_DEV_RECENT_BC], 0.0)
        # familiar device, no beneficiary change at all -> 0.0
        plain = [_hist_txn(d, device="d1") for d in range(0, 400, 40)]
        v_plain = encode_tabular(self.txn, plain)
        self.assertEqual(v_plain[IDX_FAMILIAR_DEV_RECENT_BC], 0.0)

    def test_generator_band_a5_vs_h9(self):
        """On generator ground truth: the Wave-24 signature must fire on
        a non-trivial BAND of A5 withdrawals (the own-device episodes)
        and NEVER on H9 — the deep-overlap hard negative."""
        tmp = Path(tempfile.mkdtemp())
        g = synthgen.Generator(seed=123)
        g.run(tmp)
        _, _, samples = load_samples(tmp)
        a5_w = [encode_tabular(t, h) for t, h in samples
                if t.get("is_fraud") and t.get("archetype") == "A5"
                and t["kind"] == "withdrawal"]
        h9_w = [encode_tabular(t, h) for t, h in samples
                if not t.get("is_fraud") and t.get("hn_kind") == "H9"
                and t["kind"] == "withdrawal"]
        self.assertTrue(a5_w)
        self.assertTrue(h9_w)
        a5_fire = np.mean([v[IDX_FAMILIAR_DEV_RECENT_BC] for v in a5_w])
        # design: ~40% of A5 episodes run on the victim's own device —
        # assert the band, not the point (seed jitter)
        self.assertGreater(a5_fire, 0.15)
        self.assertLess(a5_fire, 0.75)
        # H9 never fires (same-day device rule) and its tenure is always 0
        self.assertTrue(all(v[IDX_FAMILIAR_DEV_RECENT_BC] == 0.0
                            for v in h9_w))
        self.assertTrue(all(v[IDX_DEVICE_TENURE] == 0.0 for v in h9_w))
        # A5 ring-device withdrawals (novel device) must NOT fire either
        a5_ring = [v for v in a5_w if v[4] == 1.0]
        self.assertTrue(all(v[IDX_FAMILIAR_DEV_RECENT_BC] == 0.0
                            for v in a5_ring))

    def test_append_only_invariant_wave21_prefix_unchanged(self):
        """Indices 0..30 must be bit-identical to the Wave-21 encoder
        output — recompute the Wave-21 burst-shape features independently
        and compare (regression guard for the append-only contract)."""
        hist = [_hist_txn(399, kind="transfer", minute=500 + i * 5,
                          device="d1", channel="mobile") for i in range(3)]
        hist.append(_hist_txn(398, device="d1", channel="branch"))
        v = encode_tabular(self.txn, hist)
        self.assertEqual(v.shape[0], WAVE24_TABULAR_DIM)
        # idx 27: trailing-24h velocity sees the 3 same-day transfers
        # (day 399 -> dt = 1440 + 260 - (500..510) > 1440? no: 1440+260
        # minus ~500 = ~1190-1200 min <= 1440 -> all three count)
        self.assertAlmostEqual(v[IDX_VEL_24H], 3 / 12.0, places=5)
        # idx 28: channels in window {mobile} + current web -> 2/3
        self.assertAlmostEqual(v[IDX_CHAN_DIV], 2 / 3.0, places=5)
        # idx 29: devices in window {d1} + current d1 -> 1/2
        self.assertAlmostEqual(v[IDX_DEV_DIV], 1 / 2.0, places=5)
        # idx 30: no cross-state txn within 6h -> 0.0
        self.assertEqual(v[IDX_STATE_MOVE], 0.0)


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

    def test_champion_window_scores_uses_own_gnn(self):
        """Wave 28: with heterogeneous GNN towers the champion must be
        scored with embeddings from its OWN registered gnn.pt applied
        inductively to the window graph — NOT the challenger's tower
        embeddings (which collapse the champion's recall to ~0 and make
        the same-window gate meaningless)."""
        tmp = Path(tempfile.mkdtemp())
        data = tmp / "data"
        synthgen.Generator(seed=11, n_members=80, n_months=6).run(data)
        reg = Registry(root=tmp / "reg")
        art = tmp / "art"
        art.mkdir()
        champ_fusion = FraudFusion(tab_dim=27)
        torch.save(champ_fusion.state_dict(), art / "fraudfusion.pt")
        from pfa_ml.models.gnn import GraphSAGEFraud
        champ_gnn = GraphSAGEFraud()
        torch.save(champ_gnn.state_dict(), art / "gnn.pt")
        (art / "meta.json").write_text(json.dumps({"threshold": 0.5}))
        version = reg.register("fraudfusion", art, {"chosen_threshold": 0.5})
        reg.promote("fraudfusion", version, "champion")
        champ = reg.get("fraudfusion", "champion")
        # a validation window whose rows are real members of the window
        _, _, samples = load_samples(data)
        val = {"tab": np.random.rand(len(samples), 27).astype(np.float32),
               "seq": np.random.rand(len(samples), 16, 8).astype(np.float32),
               "emb": np.full((len(samples), 32), 7.0, dtype=np.float32),
               "members": [t["member_id"] for t, _ in samples],
               "y": np.array([int(t.get("is_fraud", 0)) for t, _ in samples])}
        _, probs_challenger_emb, _ = _champion_window_scores(champ, val)
        _, probs_own_gnn, _ = _champion_window_scores(champ, val,
                                                      data_dir=data)
        self.assertEqual(probs_own_gnn.shape, (len(samples),))
        # the champion's own-tower embedding path must produce DIFFERENT
        # scores than the (degenerate) challenger-embedding input
        self.assertFalse(np.allclose(probs_challenger_emb, probs_own_gnn))
        # ...and the re-embedding must be the champion gnn's inductive
        # output on the window graph, not random noise
        from pfa_ml.graph import FraudGraph
        g = FraudGraph.build(data, feat_mode="base")
        with torch.no_grad():
            e = champ_gnn.embed(torch.as_tensor(g.node_feat),
                                torch.as_tensor(g.edge_index())).numpy()
        ref_emb = np.stack([e[g.member_idx[m]]
                            for m in val["members"]]).astype(np.float32)
        champ_fusion.eval()
        with torch.no_grad():
            ref_probs = champ_fusion(
                torch.as_tensor(val["tab"]), torch.as_tensor(val["seq"]),
                torch.as_tensor(ref_emb)).numpy()
        np.testing.assert_allclose(probs_own_gnn, ref_probs, rtol=1e-5)

    def test_older_champions_score_wider_prefix(self):
        """Champions trained on the Wave-20 (27-dim) and Wave-21 (31-dim)
        encoders must score a Wave-24 (33-dim) window on their matching
        prefixes — both via _champion_window_scores and via
        adversarial.score_sample."""
        from pfa_ml import adversarial as adv
        tmp = Path(tempfile.mkdtemp())
        reg = Registry(root=tmp / "reg")
        for old_dim in (27, 31):
            art = tmp / f"art{old_dim}"
            art.mkdir()
            old = FraudFusion(tab_dim=old_dim)
            torch.save(old.state_dict(), art / "fraudfusion.pt")
            (art / "meta.json").write_text(json.dumps({"threshold": 0.5}))
            version = reg.register("fraudfusion", art,
                                   {"chosen_threshold": 0.5})
            reg.promote("fraudfusion", version, "champion")
            champ = reg.get("fraudfusion", "champion")
            val = {"tab": np.random.rand(9, TABULAR_DIM).astype(np.float32),
                   "seq": np.random.rand(9, 16, 8).astype(np.float32),
                   "emb": np.random.rand(9, 32).astype(np.float32),
                   "y": np.array([0, 1, 0, 1, 0, 1, 0, 1, 0])}
            a, probs, thr = _champion_window_scores(champ, val)
            self.assertEqual(probs.shape, (9,))
            self.assertEqual(thr, 0.5)
            # adversarial harness: load the old-dim champion and score a
            # sample through the CURRENT (wider) encoder — must not raise
            model, _, _, vs = adv.load_champion_model(reg)
            self.assertEqual(model.tab_dim, old_dim)
            txn = {"txn_id": "t", "member_id": "m", "kind": "withdrawal",
                   "amount_kobo": 100_000, "channel": "web", "state": "LA",
                   "day": 10, "minute_of_day": 600, "device_id": "d1"}
            hist = [dict(txn, txn_id="h0", day=9, kind="contribution")]
            p = adv.score_sample(model, txn, hist)
            self.assertGreaterEqual(p, 0.0)
            self.assertLessEqual(p, 1.0)


if __name__ == "__main__":
    unittest.main()

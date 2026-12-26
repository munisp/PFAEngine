"""Wave 19 tests: cost-model threshold policy, Wilson intervals, and the
promotion gate's archetype-regression guard. CPU-only, no network."""
import os
import unittest

import numpy as np

from pfa_ml.continuous import archetype_gate
from pfa_ml.threshold_policy import (CostModel, bootstrap_threshold_ci,
                                     cost_optimal_threshold,
                                     expected_cost_per_10k,
                                     recommend_threshold,
                                     threshold_floor_from_env)
from pfa_ml.train import wilson_interval

TOY_COST = CostModel(cost_fp_kobo=100, cost_fn_kobo=1_000)


class TestCostMath(unittest.TestCase):
    def test_expected_cost_hand_computed(self):
        probs = np.array([0.9, 0.8, 0.1, 0.2])
        labels = np.array([1, 1, 0, 0])
        # t=0.5: tp=2, fp=0, fn=0 -> zero cost, 5000 alerts/10k
        res = expected_cost_per_10k(probs, labels, 0.5, TOY_COST)
        self.assertEqual(res["expected_cost_kobo_per_10k"], 0.0)
        self.assertEqual(res["alerts_per_10k"], 5000.0)
        self.assertEqual(res["missed_fraud_per_10k"], 0.0)
        self.assertEqual(res["base_rate"], 0.5)
        # t=0.85: tp=1, fn=1 -> 1 fn * 1000 kobo / 4 txns * 10000
        res = expected_cost_per_10k(probs, labels, 0.85, TOY_COST)
        self.assertEqual(res["expected_cost_kobo_per_10k"], 2_500_000.0)
        self.assertEqual(res["missed_fraud_per_10k"], 2500.0)
        # t=0.15: tp=2, fp=1 (score 0.2) -> 1 fp * 100 / 4 * 10000
        res = expected_cost_per_10k(probs, labels, 0.15, TOY_COST)
        self.assertEqual(res["expected_cost_kobo_per_10k"], 250_000.0)

    def test_optimal_threshold_minimises_cost(self):
        rng = np.random.RandomState(0)
        labels = np.concatenate([np.ones(100), np.zeros(900)]).astype(int)
        probs = np.concatenate([rng.beta(8, 2, 100), rng.beta(2, 8, 900)])
        opt = cost_optimal_threshold(probs, labels, TOY_COST)
        self.assertFalse(opt["degenerate"])
        # no reference operating point beats the reported optimum
        for ref_t in (0.2, 0.35, 0.5, 0.65, 0.8):
            ref = expected_cost_per_10k(probs, labels, ref_t, TOY_COST)
            self.assertLessEqual(
                opt["expected_cost_kobo_per_10k"],
                ref["expected_cost_kobo_per_10k"] + 1e-6)
        # on well-separated data the optimum catches most fraud
        pred = probs >= opt["threshold"]
        recall = pred[labels == 1].mean()
        self.assertGreater(recall, 0.9)

    def test_optimal_prefers_fewer_alerts_on_ties(self):
        # any threshold in (0.2, 0.8] has cost 0; pick the highest
        probs = np.array([0.8, 0.85, 0.1, 0.2])
        labels = np.array([1, 1, 0, 0])
        opt = cost_optimal_threshold(probs, labels, TOY_COST)
        self.assertGreaterEqual(opt["threshold"], 0.8)
        self.assertLessEqual(opt["threshold"], 0.85)

    def test_degenerate_windows(self):
        probs = np.linspace(0.05, 0.95, 20)
        neg = cost_optimal_threshold(probs, np.zeros(20, int), TOY_COST)
        pos = cost_optimal_threshold(probs, np.ones(20, int), TOY_COST)
        self.assertTrue(neg["degenerate"])
        self.assertTrue(pos["degenerate"])
        self.assertGreater(neg["threshold"], pos["threshold"])

    def test_bootstrap_ci_sane(self):
        rng = np.random.RandomState(1)
        labels = np.concatenate([np.ones(60), np.zeros(540)]).astype(int)
        probs = np.concatenate([rng.beta(7, 3, 60), rng.beta(2, 9, 540)])
        lo, hi = bootstrap_threshold_ci(probs, labels, TOY_COST,
                                        n_boot=50, seed=5)
        self.assertLessEqual(lo, hi)
        self.assertGreaterEqual(lo, 0.0)
        self.assertLessEqual(hi, 1.0)


class TestRecommendationPolicy(unittest.TestCase):
    def setUp(self):
        rng = np.random.RandomState(2)
        self.labels = np.concatenate(
            [np.ones(80), np.zeros(720)]).astype(int)
        self.probs = np.concatenate(
            [rng.beta(7, 3, 80), rng.beta(2, 9, 720)])

    def test_max_policy_picks_higher(self):
        rec = recommend_threshold(self.probs, self.labels,
                                  mcmc_threshold=0.6, cost=TOY_COST,
                                  n_boot=25)
        self.assertEqual(rec["policy"], "max(mcmc_threshold, "
                                        "cost_threshold)")
        self.assertEqual(rec["chosen_threshold"],
                         max(0.6, rec["cost_threshold"]))
        self.assertEqual(rec["mcmc_threshold"], 0.6)
        self.assertIn("chosen", rec["expected_cost_per_10k"])
        self.assertEqual(len(rec["cost_threshold_ci95"]), 2)

    def test_floor_override_only_when_higher(self):
        rec = recommend_threshold(self.probs, self.labels,
                                  mcmc_threshold=0.4, floor=0.95,
                                  cost=TOY_COST, n_boot=25)
        self.assertEqual(rec["policy"], "env-floor-override")
        self.assertEqual(rec["chosen_threshold"], 0.95)
        self.assertEqual(rec["floor"], 0.95)
        # a floor BELOW the computed base is inert (floor never loosens)
        rec2 = recommend_threshold(self.probs, self.labels,
                                   mcmc_threshold=0.4, floor=0.05,
                                   cost=TOY_COST, n_boot=25)
        self.assertEqual(rec2["policy"], "max(mcmc_threshold, "
                                           "cost_threshold)")
        self.assertGreaterEqual(rec2["chosen_threshold"], 0.4)
        self.assertEqual(rec2["floor"], 0.05)

    def test_cost_model_assumptions_recorded(self):
        rec = recommend_threshold(self.probs, self.labels,
                                  mcmc_threshold=0.5, n_boot=25)
        cm = rec["cost_model"]
        self.assertIn("cost_fp_kobo", cm)
        self.assertIn("cost_fn_kobo", cm)
        # missing a fraud is far costlier than a review
        self.assertGreater(cm["cost_fn_kobo"], cm["cost_fp_kobo"])
        self.assertTrue(all(isinstance(cm[k], int)
                            for k in ("cost_fp_kobo", "cost_fn_kobo")))


class TestFloorEnv(unittest.TestCase):
    VAR = "ML_THRESHOLD_FLOOR"

    def tearDown(self):
        os.environ.pop(self.VAR, None)

    def test_unset(self):
        os.environ.pop(self.VAR, None)
        floor, err = threshold_floor_from_env()
        self.assertIsNone(floor)
        self.assertIsNone(err)

    def test_valid(self):
        os.environ[self.VAR] = "0.62"
        floor, err = threshold_floor_from_env()
        self.assertEqual(floor, 0.62)
        self.assertIsNone(err)

    def test_invalid_ignored_with_error(self):
        os.environ[self.VAR] = "banana"
        floor, err = threshold_floor_from_env()
        self.assertIsNone(floor)
        self.assertIsNotNone(err)
        os.environ[self.VAR] = "1.7"
        floor, err = threshold_floor_from_env()
        self.assertIsNone(floor)
        self.assertIsNotNone(err)


class TestWilsonInterval(unittest.TestCase):
    def test_bounds(self):
        lo, hi = wilson_interval(0, 30)
        self.assertEqual(lo, 0.0)
        self.assertGreater(hi, 0.0)
        self.assertLess(hi, 0.3)
        lo, hi = wilson_interval(30, 30)
        self.assertEqual(hi, 1.0)
        self.assertGreater(lo, 0.7)

    def test_shrinks_with_n(self):
        w_small = wilson_interval(3, 10)
        w_large = wilson_interval(300, 1000)
        self.assertGreater(w_small[1] - w_small[0],
                           w_large[1] - w_large[0])

    def test_contains_point_estimate(self):
        for k, n in ((0, 10), (5, 10), (10, 10), (17, 30), (1, 2)):
            lo, hi = wilson_interval(k, n)
            self.assertLessEqual(lo, k / n + 1e-9)
            self.assertGreaterEqual(hi, k / n - 1e-9)

    def test_zero_support_uninformative(self):
        self.assertEqual(wilson_interval(0, 0), (0.0, 1.0))


class TestArchetypeGate(unittest.TestCase):
    def _stats(self, spec):
        out = {}
        for arch, (k, n) in spec.items():
            lo, hi = wilson_interval(k, n)
            out[arch] = {"support": n, "recall": round(k / n, 4),
                         "wilson95": [round(lo, 4), round(hi, 4)]}
        return out

    def test_regression_blocks_promotion(self):
        # champion catches most A5 (28/30); challenger misses badly (5/30)
        champ = self._stats({"A5": (28, 30), "A2": (27, 30)})
        chall = self._stats({"A5": (5, 30), "A2": (28, 30)})
        gate = archetype_gate(chall, champ)
        self.assertFalse(gate["ok"])
        self.assertIn("A5", gate["regressions"])
        self.assertNotIn("A2", gate["regressions"])

    def test_comparable_performance_passes(self):
        champ = self._stats({"A1": (25, 30), "A5": (27, 30)})
        chall = self._stats({"A1": (26, 30), "A5": (25, 30)})
        gate = archetype_gate(chall, champ)
        self.assertTrue(gate["ok"])
        self.assertEqual(gate["regressions"], [])

    def test_small_n_flips_do_not_block(self):
        # champion 30/30 vs challenger 29/30: point recall drops 0.033
        # and Wilson lower bounds move ~0.053 < 0.10 — no false block
        champ = self._stats({"A3": (30, 30)})
        chall = self._stats({"A3": (29, 30)})
        gate = archetype_gate(chall, champ)
        self.assertTrue(gate["ok"])
        delta = gate["compared"]["A3"]["delta"]
        self.assertGreater(delta, -0.10)

    def test_one_sided_archetypes_skipped(self):
        champ = self._stats({"A1": (20, 30)})
        chall = self._stats({"A4": (0, 30)})
        gate = archetype_gate(chall, champ)
        self.assertTrue(gate["ok"])
        self.assertEqual(gate["compared"], {})


if __name__ == "__main__":
    unittest.main()

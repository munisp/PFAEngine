"""Wave 33 Track 5 — pension-score credit passport tests (stdlib only,
no network). Run from ml/:  python3 -m unittest pension_score_test

Covers: generator determinism, feature math (hand-computed), scorecard
calibration on the synthetic archetypes, and the five golden
cross-language parity vectors that internal/creditscore (Go) reproduces
exactly — the SAME event lists, features, scores and bands are asserted
in internal/creditscore/creditscore_test.go.

Honesty: calibration assertions run on SYNTHETIC archetypes (see
pension_score.py). They prove the scorecard ranks contribution behaviour
as designed, not default prediction.
"""
import unittest
from datetime import date

import pension_score as ps


class TestGenerators(unittest.TestCase):
    def test_deterministic_per_seed(self):
        for name, gen in ps.ARCHETYPES.items():
            a, b = gen(42), gen(42)
            self.assertEqual(a, b, name)
            self.assertNotEqual(a, gen(43), name)

    def test_archetypes_are_parameterized(self):
        short = ps.gen_steady_formal(1, months=12)
        self.assertEqual(len({d.year * 12 + d.month for d, _ in short}), 12)
        self.assertEqual(len(ps.gen_dormant(1, active_months=6)), 6)
        hi = ps.gen_irregular_informal(1, active_prob=0.95)
        lo = ps.gen_irregular_informal(1, active_prob=0.05)
        self.assertGreater(len(hi), len(lo))

    def test_amounts_positive_integer_kobo(self):
        for name, gen in ps.ARCHETYPES.items():
            for d, amt in gen(7):
                self.assertIsInstance(amt, int, name)
                self.assertGreater(amt, 0, name)
                self.assertLessEqual(d, ps.AS_OF, name)


class TestFeatureMath(unittest.TestCase):
    def test_empty_history_unscorable(self):
        self.assertIsNone(ps.extract_features([], ps.AS_OF))
        self.assertIsNone(ps.score_events([], ps.AS_OF))
        # zero/negative amounts are not contributions
        self.assertIsNone(ps.extract_features([(ps.AS_OF, 0)], ps.AS_OF))

    def test_hand_computed_series(self):
        # 3 active months of 100,000 kobo out of a 4-month horizon
        # (Jan,Feb,Apr active; Mar gap), as_of in Apr.
        events = [(date(2026, 1, 25), 100_000), (date(2026, 2, 25), 100_000),
                  (date(2026, 4, 25), 100_000)]
        as_of = date(2026, 4, 30)
        f = ps.extract_features(events, as_of)
        self.assertEqual(f.months_active, 3)
        self.assertEqual(f.streak_max, 2)
        self.assertEqual(f.gap_count, 1)
        self.assertEqual(f.recency_days, 5)
        self.assertEqual(f.amount_cv_bp, 0)          # identical amounts
        self.assertEqual(f.coverage_bp, 7500)        # 3/4 x10^4

    def test_cv_matches_population_formula(self):
        import math
        events = [(date(2026, 1, 10), 100_000), (date(2026, 2, 10), 200_000)]
        f = ps.extract_features(events, date(2026, 2, 28))
        # population cv of [1e5, 2e5]: mean 1.5e5, sd 5e4 -> 1/3
        self.assertEqual(f.amount_cv_bp, int(10000.0 * math.sqrt(
            2 * (1e5**2 + 2e5**2) - (3e5)**2) / 3e5))
        self.assertEqual(f.amount_cv_bp, 3333)

    def test_slope_positive_for_growth_negative_for_decay(self):
        up = [(date(2025, 12 - m, 15), 10_000 * (k + 1))
              for k, m in enumerate(range(3, -1, -1))]
        f = ps.extract_features(up, date(2025, 12, 31))
        self.assertGreater(f.balance_growth_slope_bp, 0)
        down = [(d, a) for (d, a) in reversed([(date(2025, 9 + k, 15),
                10_000 * (4 - k)) for k in range(4)])]
        f2 = ps.extract_features(down, date(2025, 12, 31))
        self.assertLess(f2.balance_growth_slope_bp, 0)

    def test_recency_uses_last_event(self):
        ev = [(date(2026, 1, 5), 1_000), (date(2026, 1, 20), 1_000)]
        f = ps.extract_features(ev, date(2026, 1, 31))
        self.assertEqual(f.recency_days, 11)


class TestScorecard(unittest.TestCase):
    def test_bounds_and_bands(self):
        f = ps.Features(36, 36, 0, 2, 478, 40, 10000)
        score, lines = ps.score_features(f)
        self.assertEqual(score, 845)
        self.assertEqual(ps.band(score), "EXCELLENT")
        self.assertEqual(len(lines), 8)  # 7 factors + base line
        self.assertTrue(any("months_active=36 points=+90" in ln for ln in lines))
        self.assertGreaterEqual(score, ps.SCORE_MIN)
        self.assertLessEqual(score, ps.SCORE_MAX)
        self.assertEqual(ps.band(300), "POOR")
        self.assertEqual(ps.band(500), "FAIR")
        self.assertEqual(ps.band(620), "GOOD")
        self.assertEqual(ps.band(720), "VERY_GOOD")
        self.assertEqual(ps.band(900), "EXCELLENT")

    def test_score_clamps_at_floor(self):
        # everything worst-case: must clamp to 300, never below
        f = ps.Features(1, 1, 40, 2000, 9000, -9000, 1000)
        score, _ = ps.score_features(f)
        self.assertEqual(score, ps.SCORE_MIN)


class TestCalibrationOnSyntheticArchetypes(unittest.TestCase):
    """House-honest: these assertions hold on SYNTHETIC data by design of
    the bins; they validate ranking behaviour, not default prediction."""

    def test_evaluation_separation(self):
        res = ps.evaluate(per_archetype=40, seed0=10_000)
        for check, ok in res["separation"].items():
            self.assertTrue(ok, f"separation check {check} failed: {res}")
        m = {k: v["mean"] for k, v in res["per_archetype"].items()}
        self.assertGreater(m["steady_formal"], 700)
        self.assertLess(m["dormant"], 450)
        self.assertGreater(m["irregular_informal"], m["churner"])
        self.assertGreater(m["churner"], m["dormant"])
        # the product story: a regular informal saver reaches FAIR+
        self.assertGreaterEqual(m["irregular_informal"], 500)


class TestGoldenParityVectors(unittest.TestCase):
    """The same five vectors are asserted byte-for-byte in
    internal/creditscore/creditscore_test.go (Go serve side). On ANY
    scorecard/feature change regenerate via pension_score.parity_vectors()
    and update BOTH tests."""

    GOLDEN = [
        ("steady_formal", 845, "EXCELLENT",
         dict(months_active=36, streak_max=36, gap_count=0, recency_days=2,
              amount_cv_bp=478, balance_growth_slope_bp=40, coverage_bp=10000)),
        ("irregular_informal", 515, "FAIR",
         dict(months_active=11, streak_max=4, gap_count=11, recency_days=5,
              amount_cv_bp=3960, balance_growth_slope_bp=72, coverage_bp=5000)),
        ("dormant", 300, "POOR",
         dict(months_active=4, streak_max=4, gap_count=28, recency_days=855,
              amount_cv_bp=329, balance_growth_slope_bp=-204, coverage_bp=1250)),
        ("growing", 825, "EXCELLENT",
         dict(months_active=18, streak_max=18, gap_count=0, recency_days=11,
              amount_cv_bp=3005, balance_growth_slope_bp=574, coverage_bp=10000)),
        ("churner", 415, "POOR",
         dict(months_active=13, streak_max=3, gap_count=23, recency_days=3,
              amount_cv_bp=4963, balance_growth_slope_bp=-109, coverage_bp=3611)),
    ]
    SEEDS = {"steady_formal": 101, "irregular_informal": 202, "dormant": 303,
             "growing": 404, "churner": 505}

    def test_golden_vectors(self):
        for name, want_score, want_band, want_feats in self.GOLDEN:
            events = ps.ARCHETYPES[name](self.SEEDS[name])
            score, feats, _ = ps.score_events(events, ps.AS_OF)
            self.assertEqual(feats, ps.Features(**want_feats), name)
            self.assertEqual(score, want_score, name)
            self.assertEqual(ps.band(score), want_band, name)


if __name__ == "__main__":
    unittest.main()

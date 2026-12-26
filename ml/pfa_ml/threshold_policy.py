"""Cost-model threshold policy for the fraud decision threshold.

Wave 19 — honest review follow-up: the Wave 17 champion (v2) runs at the
MCMC-calibrated threshold 0.3713, which yields precision 0.17 on the
chronological validation window — ~5 false alarms per caught fraud, a
heavy review load on investigators. This module makes the trade-off
explicit: instead of trusting the MCMC posterior mean alone, we solve
for the threshold that minimises EXPECTED COST per 10k transactions at
the observed validation base rate, and take

    chosen = max(mcmc_threshold, cost_threshold)

i.e. the more conservative (higher) of the two calibrations — the cost
model may only RAISE the operating threshold (reducing false-positive
load) when the cost of a false positive genuinely outweighs the marginal
missed fraud, never lower it below the Bayesian calibration. An ops-set
environment floor (ML_THRESHOLD_FLOOR, passed in by the caller) overrides
only when it is HIGHER than both — a floor can tighten, never loosen.

Cost model (documented assumptions, integer kobo):
  cost_fp  — one false positive = one analyst review.
             Assumption: 15 min/alert at a loaded analyst cost of
             N2,000/hour  ->  N500/alert  = 50,000 kobo.
  cost_fn  — one missed fraud transaction = expected net fraud loss.
             Assumption: expected fraud withdrawal ~ N900,000 (approx 3x
             median monthly salary in the synthetic population, matching
             the A1/A5 drain magnitudes), 20% recovery/clawback ->
             N720,000 net = 72,000,000 kobo.

Expected cost per 10k transactions at threshold t, base rate pi:

    cost(t) = 10000 * [ pi * FNR(t) * cost_fn + (1 - pi) * FPR(t) * cost_fp ]

All rates are measured empirically on the (chronological) validation
scores — no distributional assumption beyond the sample. The bootstrap
CI resamples validation (score, label) pairs with replacement and
re-solves for the cost-optimal threshold per replicate.

Honesty note: with realistic Nigerian cost asymmetry (a missed fraud is
~3 orders of magnitude costlier than a review), the cost-optimal
threshold will usually sit BELOW the MCMC threshold, in which case the
max() policy keeps the MCMC value and the recorded recommendation is
"no change justified on cost grounds" — the precision complaint is then
an analyst-capacity/workflow issue, not a threshold mis-calibration. We
report what the data gives; we do not tune costs to hit a target.
"""
from __future__ import annotations

import os
from dataclasses import dataclass

import numpy as np

# ---- documented cost-model assumptions --------------------------------
ANALYST_REVIEW_MINUTES = 15.0
ANALYST_LOADED_NAIRA_PER_HOUR = 2_000.0
EXPECTED_FRAUD_LOSS_NAIRA = 900_000.0
EXPECTED_RECOVERY_RATE = 0.20


@dataclass(frozen=True)
class CostModel:
    """Per-event costs in integer kobo."""
    cost_fp_kobo: int = int(ANALYST_LOADED_NAIRA_PER_HOUR
                            * (ANALYST_REVIEW_MINUTES / 60.0) * 100)
    cost_fn_kobo: int = int(EXPECTED_FRAUD_LOSS_NAIRA
                            * (1.0 - EXPECTED_RECOVERY_RATE) * 100)

    def assumptions(self) -> dict:
        return {
            "analyst_review_minutes_per_alert": ANALYST_REVIEW_MINUTES,
            "analyst_loaded_naira_per_hour": ANALYST_LOADED_NAIRA_PER_HOUR,
            "expected_fraud_loss_naira_per_missed_txn":
                EXPECTED_FRAUD_LOSS_NAIRA,
            "expected_recovery_rate": EXPECTED_RECOVERY_RATE,
            "cost_fp_kobo": self.cost_fp_kobo,
            "cost_fn_kobo": self.cost_fn_kobo,
        }


DEFAULT_COST_MODEL = CostModel()

# Candidate-threshold grid resolution for the cost sweep.
_GRID_QUANTILES = 257


def threshold_floor_from_env(env_var: str = "ML_THRESHOLD_FLOOR"
                             ) -> tuple[float | None, str | None]:
    """12-factor override: ops-mandated minimum decision threshold.
    Returns (floor, error). Invalid values are ignored (fail-open to the
    computed policy, with the parse error returned for the audit log)."""
    raw = os.getenv(env_var)
    if raw is None or raw.strip() == "":
        return None, None
    try:
        v = float(raw)
        if not 0.0 < v < 1.0:
            return None, f"{env_var}={raw!r} outside (0, 1); ignored"
        return v, None
    except ValueError:
        return None, f"{env_var}={raw!r} not a float; ignored"


def _confusion_at(probs: np.ndarray, labels: np.ndarray,
                  thresholds: np.ndarray):
    """Vectorised TP/FP/FN at each candidate threshold.

    Sorts once, then uses searchsorted + cumulative positives, so a full
    grid sweep is O(n log n + |grid|)."""
    order = np.argsort(probs, kind="mergesort")
    s = probs[order]
    l = labels[order].astype(np.int64)
    cpos = np.concatenate([[0], np.cumsum(l)])
    total_pos = int(cpos[-1])
    n = len(s)
    idx = np.searchsorted(s, thresholds, side="left")
    tp = total_pos - cpos[idx]
    fp = (n - idx) - tp
    fn = total_pos - tp
    return tp, fp, fn


def expected_cost_per_10k(probs, labels, threshold: float,
                          cost: CostModel = DEFAULT_COST_MODEL) -> dict:
    """Expected cost (kobo) of operating at `threshold` per 10k scored
    transactions, at the observed base rate of `labels`."""
    probs = np.asarray(probs, dtype=np.float64)
    labels = np.asarray(labels).astype(int)
    n = len(labels)
    if n == 0:
        return {"threshold": float(threshold), "base_rate": 0.0,
                "expected_cost_kobo_per_10k": 0.0,
                "alerts_per_10k": 0.0, "missed_fraud_per_10k": 0.0}
    tp, fp, fn = _confusion_at(probs, labels,
                               np.asarray([threshold], dtype=np.float64))
    tp, fp, fn = int(tp[0]), int(fp[0]), int(fn[0])
    base_rate = float(labels.mean())
    cost_kobo = (fp * cost.cost_fp_kobo + fn * cost.cost_fn_kobo) / n * 10_000
    return {"threshold": float(threshold),
            "base_rate": base_rate,
            "expected_cost_kobo_per_10k": float(cost_kobo),
            "alerts_per_10k": (tp + fp) / n * 10_000,
            "missed_fraud_per_10k": fn / n * 10_000}


def cost_optimal_threshold(probs, labels,
                           cost: CostModel = DEFAULT_COST_MODEL) -> dict:
    """Sweep candidate thresholds and return the expected-cost minimiser.
    Ties are broken toward the HIGHER threshold (fewer alerts at equal
    expected cost)."""
    probs = np.asarray(probs, dtype=np.float64)
    labels = np.asarray(labels).astype(int)
    n = len(labels)
    if n == 0 or labels.sum() == 0 or labels.sum() == n:
        # Degenerate window (no positives or no negatives): no empirical
        # trade-off exists — sit at the conservative end and say so.
        t = 0.99 if labels.sum() == 0 else 0.01
        return {"threshold": t, "degenerate": True,
                "expected_cost_kobo_per_10k": 0.0}
    # Exact candidate set: the observed scores themselves (argmin is
    # exact), decimated to a quantile grid only when scores are
    # near-continuous and the sweep would be needlessly large.
    uniq = np.unique(probs)
    if len(uniq) <= _GRID_QUANTILES * 8:
        grid = uniq
    else:
        grid = np.unique(np.quantile(
            uniq, np.linspace(0.0, 1.0, _GRID_QUANTILES * 8)))
    grid = grid[(grid > 0.0) & (grid < 1.0)]
    tp, fp, fn = _confusion_at(probs, labels, grid)
    costs = (fp * cost.cost_fp_kobo + fn * cost.cost_fn_kobo) / n * 10_000
    best = float(costs.min())
    # ties -> highest threshold (fewest alerts at minimal cost)
    t = float(grid[costs <= best + 1e-9].max())
    return {"threshold": t, "degenerate": False,
            "expected_cost_kobo_per_10k": best}


def bootstrap_threshold_ci(probs, labels,
                           cost: CostModel = DEFAULT_COST_MODEL,
                           n_boot: int = 400, seed: int = 31
                           ) -> tuple[float, float]:
    """Percentile bootstrap (2.5%, 97.5%) over the cost-optimal threshold,
    resampling (score, label) pairs with replacement. With discrete scores
    the CI can collapse to a point — that is reported honestly."""
    probs = np.asarray(probs, dtype=np.float64)
    labels = np.asarray(labels).astype(int)
    n = len(labels)
    if n == 0:
        return (0.0, 1.0)
    rng = np.random.RandomState(seed)
    vals = np.empty(n_boot, dtype=np.float64)
    for b in range(n_boot):
        idx = rng.randint(0, n, n)
        vals[b] = cost_optimal_threshold(probs[idx], labels[idx],
                                         cost)["threshold"]
    return (float(np.percentile(vals, 2.5)),
            float(np.percentile(vals, 97.5)))


def recommend_threshold(probs, labels, mcmc_threshold: float,
                        floor: float | None = None,
                        cost: CostModel = DEFAULT_COST_MODEL,
                        n_boot: int = 400, seed: int = 31) -> dict:
    """Full threshold recommendation for a trained candidate.

    chosen = max(mcmc_threshold, cost_threshold); an ops floor (when
    provided and higher) overrides. Returns an auditable record — every
    input, both candidate thresholds, the bootstrap CI, the policy string
    and the expected cost of each operating point per 10k transactions.
    """
    probs = np.asarray(probs, dtype=np.float64)
    labels = np.asarray(labels).astype(int)
    opt = cost_optimal_threshold(probs, labels, cost)
    ci = bootstrap_threshold_ci(probs, labels, cost, n_boot=n_boot,
                                seed=seed)
    cost_thr = float(opt["threshold"])
    base = max(float(mcmc_threshold), cost_thr)
    if floor is not None and floor > base:
        chosen, policy = float(floor), "env-floor-override"
    else:
        chosen, policy = base, "max(mcmc_threshold, cost_threshold)"
    return {
        "cost_model": cost.assumptions(),
        "base_rate": float(labels.mean()) if len(labels) else 0.0,
        "mcmc_threshold": float(mcmc_threshold),
        "cost_threshold": cost_thr,
        "cost_threshold_ci95": [ci[0], ci[1]],
        "cost_sweep_degenerate": bool(opt["degenerate"]),
        "floor": float(floor) if floor is not None else None,
        "chosen_threshold": float(chosen),
        "policy": policy,
        "expected_cost_per_10k": {
            "mcmc": expected_cost_per_10k(probs, labels,
                                          float(mcmc_threshold), cost),
            "cost_optimal": expected_cost_per_10k(probs, labels,
                                                  cost_thr, cost),
            "chosen": expected_cost_per_10k(probs, labels, chosen, cost),
        },
    }

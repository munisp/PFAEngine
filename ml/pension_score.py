"""PENSION-SCORE CREDIT PASSPORT — training/reference side (Wave 33, Track 5).

A consent-based 300-900 credit score derived from RSA contribution
history, aimed at the credit invisibility of informal-sector workers:
~80% of Nigerian workers are informal and have no bureau file, but many
carry years of micro-pension (PPP) contribution history. Under NDPA 2023
consent, that history is a portable, member-owned credit signal a
partner lender/telco/landlord can pull through the B2B API
(GET /api/v1/partner/credit-score/{rsaID}).

This module is the TRAINING/REFERENCE side. The SERVE side is the Go
engine internal/creditscore, which mirrors the feature math and the
scorecard EXACTLY (cross-language parity is pinned by golden vectors in
ml/pension_score_test.py and internal/creditscore/creditscore_test.go).
THE SCORECARD TABLE BELOW IS THE SINGLE SOURCE OF TRUTH — any change
must be made in both places and the golden vectors regenerated.

Model: an additive scorecard (logistic-style point allocation). Each
feature maps through a piecewise bin to a signed point award; the score
is BASE + sum(points), clamped to [300, 900]. A scorecard (not a learned
model) is deliberate: it is explainable per-factor to the member
(NDPA-grade transparency), stable under tiny data, and auditable by
PenCom. The bins/weights below are hand-set priors, NOT fitted — see the
honesty note at the bottom.

Feature definitions (canonical; integer kobo in, float64 intermediate):

  months_active            count of months with >= 1 contribution
  streak_max               longest run of consecutive active months
  gap_count                zero-contribution months strictly after the
                           first active month (index 0 is always active)
  recency_days             days from the last contribution to as_of
  amount_cv_bp             coefficient of variation (population) of the
                           ACTIVE-month amounts, x10^4 (basis points):
                           int(10000 * sqrt(n*sum(a^2) - sum(a)^2) / sum(a))
                           (0 when a single active month or sum == 0)
  balance_growth_slope_bp  least-squares slope of the DENSE monthly
                           amount series a[i] over month index i
                           (x = 0..H-1, zeros included), normalised by
                           the mean active-month amount, x10^4:
                           num = H*sum(i*a[i]) - sum(i)*sum(a[i])
                           den = H*sum(i^2)   - sum(i)^2   (>0 for H>=2)
                           int(num * 10000.0 / (den * mean_active))
                           (0 when H < 2 or mean_active == 0)
  coverage_bp              months_active / H x10^4, integer division,
                           H = months from first contribution month to
                           the as-of month inclusive.

Float note: cv and slope use IEEE-754 float64 with the exact expressions
above (same operand order) in both Python and Go; truncation int() /
int(f) truncates toward zero in both. Golden vectors pin the parity.

Determinism: generators are seeded (random.Random(seed)); the
evaluation reference date is fixed (AS_OF). No network, stdlib only.

HONESTY NOTE: the scorecard is calibrated against SYNTHETIC archetypes
below, shaped from public-domain knowledge of the Nigerian CPS — not
repayment outcomes. steady_formal > 700 and dormant < 450 hold on the
synthetic set by construction of the bins, which demonstrates the
scorecard RANKS contribution behaviour as intended; it says nothing
about default prediction. Real calibration needs production contribution
histories joined to partner repayment outcomes, and likely CBN
credit-bureau / open-banking guidance, before any lending decision use.
"""
from __future__ import annotations

import math
import random
from dataclasses import dataclass, field
from datetime import date, timedelta

SCORE_MIN = 300
SCORE_MAX = 900
SCORE_BASE = 300

# Fixed reference "today" for the synthetic evaluation so every run is
# byte-identical (the Go serve side takes the wall clock instead).
AS_OF = date(2026, 2, 28)

MAX_CONSENT_DAYS = 365  # NDPA consent ceiling, mirrored in Go.

BANDS = [  # (inclusive lower bound, band)
    (810, "EXCELLENT"),
    (720, "VERY_GOOD"),
    (620, "GOOD"),
    (500, "FAIR"),
    (0, "POOR"),
]

# --- THE SCORECARD (single source of truth; mirror in Go) --------------
# Each rule: (threshold, points). The FIRST rule whose threshold the
# feature value meets (rules listed best-first) awards its points.

SCORECARD = {
    # months_active: depth of history (capped value at 36+).
    "months_active": [(36, 90), (24, 80), (12, 70), (6, 45), (3, 25), (1, 10)],
    # streak_max: longest unbroken run — the single strongest
    # discipline signal.
    "streak_max": [(24, 120), (12, 110), (6, 70), (3, 40), (1, 20)],
    # gap_count: zero months after the first contribution. Negative
    # points once gaps pile up.
    "gap_count": [(0, 50)],  # handled by gap_points() below (descending scale)
    # recency_days: how fresh the last contribution is.
    "recency_days": [(45, 50), (90, 35), (180, 10), (365, -20)],
    # amount_cv_bp: contribution-size stability (low volatility good).
    "amount_cv_bp": [(1500, 35), (3500, 25), (6000, 10)],
    # balance_growth_slope_bp: are monthly amounts growing?
    "balance_growth_slope_bp": [(500, 50), (0, 30), (-500, 10)],
    # coverage_bp: share of the horizon with contributions.
    "coverage_bp": [(9500, 170), (8000, 150), (6000, 110), (4000, 90), (2000, 35)],
}


def gap_points(gap_count: int) -> int:
    """gap_count awards descend: 0 gaps is best, heavy gapping penalised."""
    if gap_count <= 0:
        return 50
    if gap_count == 1:
        return 40
    if gap_count <= 3:
        return 15
    if gap_count <= 6:
        return -20
    if gap_count <= 12:
        return -50
    return -100


def recency_points(recency_days: int) -> int:
    for threshold, pts in SCORECARD["recency_days"]:
        if recency_days <= threshold:
            return pts
    return -80


def cv_points(amount_cv_bp: int) -> int:
    for threshold, pts in SCORECARD["amount_cv_bp"]:
        if amount_cv_bp <= threshold:
            return pts
    return -10


def slope_points(slope_bp: int) -> int:
    for threshold, pts in SCORECARD["balance_growth_slope_bp"]:
        if slope_bp >= threshold:
            return pts
    return -20


def _ascending_points(feature: str, value: int) -> int:
    """months_active / streak_max / coverage_bp: first rule whose
    threshold the value meets (rules listed best-first)."""
    for threshold, pts in SCORECARD[feature]:
        if value >= threshold:
            return pts
    return 0


# --- features -------------------------------------------------------------


@dataclass(frozen=True)
class Features:
    """One member's scorecard inputs. All integer (bp = x10^4)."""

    months_active: int
    streak_max: int
    gap_count: int
    recency_days: int
    amount_cv_bp: int
    balance_growth_slope_bp: int
    coverage_bp: int


def _month_key(d: date) -> int:
    return d.year * 12 + (d.month - 1)


def extract_features(events: list[tuple[date, int]], as_of: date) -> Features | None:
    """Build the feature vector from contribution events
    [(date, amount_kobo)]. Returns None when there is nothing to score
    (no contributions — the serve side answers 404 NO_HISTORY)."""
    events = [(d, int(a)) for d, a in events if a > 0]
    if not events:
        return None
    first = min(d for d, _ in events)
    last = max(d for d, _ in events)
    idx0 = _month_key(first)
    horizon = max(_month_key(as_of) - idx0 + 1, 1)

    amounts = [0] * horizon
    for d, a in events:
        i = _month_key(d) - idx0
        if 0 <= i < horizon:
            amounts[i] += a

    months_active = sum(1 for a in amounts if a > 0)
    streak = streak_max = 0
    for a in amounts:
        streak = streak + 1 if a > 0 else 0
        streak_max = max(streak_max, streak)
    gap_count = sum(1 for a in amounts[1:] if a == 0)
    recency_days = (as_of - last).days

    active = [a for a in amounts if a > 0]
    n = len(active)
    s = sum(float(a) for a in active)
    q = sum(float(a) * float(a) for a in active)
    if n <= 1 or s <= 0:
        amount_cv_bp = 0
    else:
        v = n * q - s * s
        amount_cv_bp = int(10000.0 * math.sqrt(max(v, 0.0)) / s)

    if horizon < 2 or s <= 0:
        slope_bp = 0
    else:
        sum_i = sum(range(horizon))
        sum_i2 = sum(i * i for i in range(horizon))
        sum_ia = sum(i * float(amounts[i]) for i in range(horizon))
        sum_a = sum(float(a) for a in amounts)
        num = horizon * sum_ia - sum_i * sum_a
        den = horizon * sum_i2 - sum_i * sum_i  # > 0 for horizon >= 2
        mean_active = s / n
        slope_bp = int(num * 10000.0 / (den * mean_active))

    coverage_bp = (months_active * 10000) // horizon
    return Features(
        months_active=months_active,
        streak_max=streak_max,
        gap_count=gap_count,
        recency_days=recency_days,
        amount_cv_bp=amount_cv_bp,
        balance_growth_slope_bp=slope_bp,
        coverage_bp=coverage_bp,
    )


# --- scoring ---------------------------------------------------------------


def score_features(f: Features) -> tuple[int, list[str]]:
    """Score a feature vector; returns (score, explanation lines). The
    explanation lines are member-facing (NDPA transparency): one line per
    factor with the points it contributed."""
    parts = [
        ("months_active", f.months_active,
         _ascending_points("months_active", f.months_active),
         "depth of contribution history"),
        ("streak_max", f.streak_max,
         _ascending_points("streak_max", f.streak_max),
         "longest unbroken contribution streak"),
        ("gap_count", f.gap_count, gap_points(f.gap_count),
         "missed months after first contributing"),
        ("recency_days", f.recency_days, recency_points(f.recency_days),
         "days since the last contribution"),
        ("amount_cv_bp", f.amount_cv_bp, cv_points(f.amount_cv_bp),
         "stability of contribution amounts"),
        ("balance_growth_slope_bp", f.balance_growth_slope_bp,
         slope_points(f.balance_growth_slope_bp),
         "growth trend of monthly contributions"),
        ("coverage_bp", f.coverage_bp,
         _ascending_points("coverage_bp", f.coverage_bp),
         "share of months with a contribution"),
    ]
    total = SCORE_BASE
    lines = []
    for name, value, pts, blurb in parts:
        total += pts
        lines.append(f"{name}={value} points={pts:+d} ({blurb})")
    score = max(SCORE_MIN, min(SCORE_MAX, total))
    lines.append(f"base={SCORE_BASE} total={total} clamped=[{SCORE_MIN},{SCORE_MAX}]")
    return score, lines


def score_events(events: list[tuple[date, int]], as_of: date) -> tuple[int, Features, list[str]] | None:
    f = extract_features(events, as_of)
    if f is None:
        return None
    score, lines = score_features(f)
    return score, f, lines


def band(score: int) -> str:
    for lo, name in BANDS:
        if score >= lo:
            return name
    return "POOR"


# --- synthetic archetype generators -----------------------------------------
# Shaped from public-domain CPS knowledge (PRA 2014: employer 10% +
# employee 8% of basic+housing+transport; micro-pension/PPP informal
# contributions are small and irregular). Amounts are integer kobo.
# Each generator returns events over a horizon ending at AS_OF.


def _month_date(idx_from_asof: int, day: int, as_of: date) -> date:
    """Date `day` of the month `idx_from_asof` months before as_of's month
    (0 = as_of's own month)."""
    k = _month_key(as_of) - idx_from_asof
    y, m0 = divmod(k, 12)
    last_day = (date(y + (m0 + 1) // 12, (m0 + 1) % 12 + 1, 1) - timedelta(days=1)).day
    return date(y, m0 + 1, min(day, last_day))


def gen_steady_formal(seed: int, months: int = 36, salary_kobo: int | None = None,
                      as_of: date = AS_OF) -> list[tuple[date, int]]:
    """Formal-sector CPS member: employer+employee 18% remitted every
    month around salary day, small payroll jitter, ~5%/yr merit growth."""
    rng = random.Random(seed)
    if salary_kobo is None:
        salary_kobo = rng.randint(150_000_00, 600_000_00)
    events = []
    for ago in range(months - 1, -1, -1):
        growth = 1.0 + 0.05 * ((months - 1 - ago) // 12)
        jitter = 1.0 + rng.uniform(-0.03, 0.03)
        amount = int(salary_kobo * 0.18 * growth * jitter)
        events.append((_month_date(ago, rng.randint(25, 28), as_of), amount))
    return events


def gen_irregular_informal(seed: int, months: int = 24,
                           active_prob: float = 0.55,
                           as_of: date = AS_OF) -> list[tuple[date, int]]:
    """Informal micro-pension (PPP) saver: contributes when there is
    trading surplus — roughly every other month, small volatile amounts."""
    rng = random.Random(seed)
    events = []
    for ago in range(months - 1, -1, -1):
        if rng.random() < active_prob:
            amount = rng.randint(2_000_00, 15_000_00)
            events.append((_month_date(ago, rng.randint(1, 28), as_of), amount))
    return events


def gen_dormant(seed: int, active_months: int = 4, dormant_months: int = 28,
                as_of: date = AS_OF) -> list[tuple[date, int]]:
    """Contributed briefly, then went silent (job loss, exit to informal
    sector): a handful of old contributions and nothing since."""
    rng = random.Random(seed)
    base = rng.randint(20_000_00, 60_000_00)
    events = []
    for k in range(active_months):
        ago = dormant_months + (active_months - 1 - k)
        amount = int(base * (1.0 + rng.uniform(-0.05, 0.05)))
        events.append((_month_date(ago, rng.randint(24, 28), as_of), amount))
    return events


def gen_growing(seed: int, months: int = 18, start_kobo: int = 20_000_00,
                growth: float = 0.06, as_of: date = AS_OF) -> list[tuple[date, int]]:
    """Trader whose business is scaling: contributes every month, amounts
    compounding up a few percent monthly."""
    rng = random.Random(seed)
    events = []
    for ago in range(months - 1, -1, -1):
        k = months - 1 - ago
        amount = int(start_kobo * (1.0 + growth) ** k * (1.0 + rng.uniform(-0.02, 0.02)))
        events.append((_month_date(ago, rng.randint(10, 20), as_of), amount))
    return events


def gen_churner(seed: int, months: int = 36, as_of: date = AS_OF) -> list[tuple[date, int]]:
    """Stops and restarts: bursts of 2-4 contributing months separated by
    3-7 silent months, volatile amounts (gig / seasonal work)."""
    rng = random.Random(seed)
    active = [False] * months
    i = 0
    while i < months:
        burst = rng.randint(2, 4)
        for j in range(i, min(i + burst, months)):
            active[j] = True
        i += burst + rng.randint(3, 7)
    events = []
    for ago in range(months - 1, -1, -1):
        if active[months - 1 - ago]:
            amount = rng.randint(5_000_00, 40_000_00)
            events.append((_month_date(ago, rng.randint(1, 28), as_of), amount))
    return events


ARCHETYPES = {
    "steady_formal": gen_steady_formal,
    "irregular_informal": gen_irregular_informal,
    "dormant": gen_dormant,
    "growing": gen_growing,
    "churner": gen_churner,
}


# --- evaluation -------------------------------------------------------------


def evaluate(per_archetype: int = 40, seed0: int = 10_000,
             as_of: date = AS_OF) -> dict:
    """Score the synthetic population. Returns per-archetype mean/min/max
    and the separation checks the unittest asserts. Honest framing: this
    shows the scorecard RANKS the archetypes as designed on synthetic
    data — it is not evidence of default prediction."""
    out = {"as_of": as_of.isoformat(), "per_archetype": {}}
    for name, gen in ARCHETYPES.items():
        scores = []
        for k in range(per_archetype):
            res = score_events(gen(seed0 + k), as_of)
            if res is not None:
                scores.append(res[0])
        scores.sort()
        out["per_archetype"][name] = {
            "n": len(scores),
            "mean": sum(scores) / len(scores),
            "min": scores[0],
            "max": scores[-1],
        }
    m = {k: v["mean"] for k, v in out["per_archetype"].items()}
    out["separation"] = {
        "steady_formal_gt_700": m["steady_formal"] > 700,
        "dormant_lt_450": m["dormant"] < 450,
        "steady_gt_irregular": m["steady_formal"] > m["irregular_informal"],
        "irregular_gt_churner": m["irregular_informal"] > m["churner"],
        "churner_gt_dormant": m["churner"] > m["dormant"],
    }
    out["separation"]["all_pass"] = all(out["separation"].values())
    return out


# --- cross-language parity vectors -------------------------------------------


def parity_vectors(as_of: date = AS_OF) -> list[dict]:
    """Five golden vectors (one per archetype, fixed seeds) reproduced
    EXACTLY by the Go scorer in internal/creditscore. Regenerate with:
        python3 -c "import json,pension_score as p,datetime as d; \
            print(json.dumps(p.parity_vectors(), indent=1))"
    and paste the events/score/band into creditscore_test.go on ANY
    scorecard change."""
    vectors = []
    seeds = {"steady_formal": 101, "irregular_informal": 202, "dormant": 303,
             "growing": 404, "churner": 505}
    for name in ["steady_formal", "irregular_informal", "dormant", "growing", "churner"]:
        events = ARCHETYPES[name](seeds[name])
        score, feats, _ = score_events(events, as_of)
        vectors.append({
            "archetype": name,
            "as_of": as_of.isoformat(),
            "events": [[d.isoformat(), a] for d, a in events],
            "features": feats.__dict__,
            "score": score,
            "band": band(score),
        })
    return vectors


if __name__ == "__main__":
    import json

    print(json.dumps(evaluate(), indent=1))

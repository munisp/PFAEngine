# PFAEngine ML/AI stack — PyTorch (CPU-first) fraud/credit/GNN platform

Real end-to-end stack: synthetic Nigerian-pattern data generation, production
Postgres -> lakehouse extraction, FraudFusion (tabular MLP + GRU sequence
encoder + GNN embedding), GraphSAGE-style GNN, MCMC Bayesian threshold
calibration, MLflow-compatible model registry with champion/challenger,
A/B routing, drift monitoring (PSI/KS), CPU inference service, Ray
distributed training (local fallback), and a continuous-training driver
that retrains from platform data.

## Layout

- `pfa_ml/synthgen.py` — realistic Nigerian pension synthetic data (salary-cycle
  timing, 36 states + FCT, employer payroll batches, fraud archetypes:
  dormant-then-large, velocity spike, geo-jump, agent bust-out, account takeover)
- `pfa_ml/features.py` — deterministic tabular/sequence feature encoding
- `pfa_ml/graph.py` — member–employer–agent–device graph construction
- `pfa_ml/models/` — FraudFusion, GNN (GraphSAGE, pure PyTorch), MCMC calibrator
- `pfa_ml/extract.py` — production Postgres -> parquet lakehouse extraction
- `pfa_ml/train.py` — real training loops -> versioned artifacts + registry
- `pfa_ml/threshold_policy.py` — documented cost model (analyst review
  cost vs expected fraud loss) -> cost-optimal threshold with bootstrap
  CI, combined with the MCMC calibration as max(mcmc, cost)
- `pfa_ml/registry.py` — file-based registry (models/registry.json) with
  champion/challenger slots; mirrors every register/promote to MLflow
  (runs, metrics, params, artifacts, stage tags) when MLFLOW_TRACKING_URI
  is set — verified live against a real mlflow 3.19.0 server
  (../docs/MLFLOW.md); fail-soft when mlflow/server is absent
- `pfa_ml/serve.py` — CPU inference HTTP service (champion model, A/B split,
  graceful fallback signal so Go falls back to the rules engine)
- `pfa_ml/drift.py` — PSI + KS drift detection with alert thresholds
- `pfa_ml/abtest.py` — deterministic hash-split A/B + two-proportion z-test
- `pfa_ml/raydist.py` — Ray data-parallel training when ray is installed,
  single-process fallback otherwise
- `pfa_ml/continuous.py` — extract -> poison-guard -> train -> same-window
  champion gate -> promote-if-better -> adversarial report
- `pfa_ml/adversarial.py` — evasion suite (per-archetype mutations),
  poisoning guard for incoming labeled data, JSON report writer
- `tests/` — unittest suite (no GPU, no network, no PG required)

## Champion status (Wave 17)

**Champion: fraudfusion v2** (`models/fraudfusion/v2/`, promoted by the
continuous.py gate). v1's recorded `fusion_val_auc=1.0` was an artifact of
an over-separable synthetic generator (no hard negatives). Wave 17 added
hard negatives (H1-H5+deep variants: salary bulk spikes, dormant-then-small
reactivation, family device sharing, agent enrolment farming, near-threshold
top-ups, legit new-device/travel withdrawals) plus device churn, and the
promotion gate now scores the incumbent champion **on the same validation
window** as the challenger instead of trusting stale recorded metrics:

| version | recorded fusion_val_auc | same-window auc (hard data) | stage |
|---------|-------------------------|------------------------------|-------|
| v1      | 1.0 (inflated)          | 0.9607                       | archived |
| v2      | 0.9783 (honest)         | 0.9783                       | champion |

v2 won the gate by +0.0176 ≥ 0.005 min_gain. Its per-archetype recall and
adversarial evasion rates are in `models/fraudfusion/v2/meta.json` and
`models/adversarial_report.json`; the promotion decision is in
`models/continuous_log.jsonl`.

## Champion status (Wave 19)

**Champion: fraudfusion v3** (`models/fraudfusion/v3/`), promoted by the
continuous.py gate on the same boosted validation window:

| version | recorded fusion_val_auc | same-window auc | stage |
|---------|-------------------------|-----------------|-------|
| v1      | 1.0 (inflated)          | —               | archived |
| v2      | 0.9783 (honest)         | 0.9504          | archived |
| v3      | 0.9848 (honest)         | 0.9848          | champion |

Wave 19 closed the two honest-review findings from Wave 17:

1. **Threshold cost model** (`pfa_ml/threshold_policy.py`). cost_fp = one
   analyst review (15 min at ₦2,000/h loaded = ₦500 = 50,000 kobo);
   cost_fn = expected net fraud loss per missed txn (₦900,000 gross, 20%
   recovery = ₦720,000 = 72,000,000 kobo). The cost-optimal threshold on
   the v3 validation window is 0.0029 (bootstrap 95% CI [0.0027, 0.0289])
   — far BELOW the MCMC calibration 0.2088, because a missed fraud is
   ~3 orders of magnitude costlier than a review. The policy therefore
   kept the MCMC value: `chosen = max(mcmc, cost) = 0.2088`, i.e. the
   precision complaint is an analyst-capacity/workflow issue, not a
   threshold mis-calibration — reported as found, not tuned. An ops floor
   (`ML_THRESHOLD_FLOOR`) can only raise the operating point. Both
   thresholds, the CI, the cost model and the expected cost per 10k
   txns of each operating point are recorded in
   `models/fraudfusion/v3/meta.json` and wired into
   `models/adversarial_report.json`.
2. **Per-archetype validation support** (`pfa_ml/synthgen.py`). v2's
   A1/A5 recall of 0.0 rested on support n=2/n=10 — statistically
   meaningless. The generator now tops up each archetype to ≥30 fraud
   txns inside the chronological validation window by adding victims
   whose episodes land in that window (oversampling WITHIN the fraud
   class, biased late — a documented distribution shift). The
   transaction-level base rate stays far below the 5% bound (~0.6%
   overall; the boost budget is derived from the cap with a 50% safety
   margin, so on small datasets the bound wins and the target is
   best-effort). Recall is now reported with Wilson 95% intervals, and
   the promotion gate blocks any challenger that regresses an
   archetype's Wilson lower bound by > 0.10 vs the champion on the same
   window (small-n flip guard).

v3 metrics (chosen threshold 0.2088): precision 0.3705, recall 0.8667.
Per-archetype recall [Wilson 95% CI], support n=30 (A2 n=45):
A1 0.367 [0.219, 0.545] — genuinely hard: dormant-then-large is
near-identical to the H2c legit-retiree drain; A2 0.956 [0.852, 0.988];
A3 1.0 [0.887, 1.0]; A4 1.0 [0.887, 1.0]; A5 0.967 [0.833, 0.994]
(v2's Wilson LB on A5 was 0.006 on the same window — v3 fixed the A5
blindness). Adversarial evasion: overall 0.627 (A1 0.969, A3 0.941,
A4 1.0 remain the weak surface; A2 0.113). Gate record in
`models/continuous_log.jsonl`. Data source: synthetic (PG unreachable
from the training harness; tagged `data_source` in meta).

## Champion status (Wave 20)

**Champion: fraudfusion v4** (`models/fraudfusion/v4/`), promoted by the
continuous.py gate on the same validation window:

| version | recorded fusion_val_auc | same-window auc | stage |
|---------|-------------------------|-----------------|-------|
| v1      | 1.0 (inflated)          | —               | archived |
| v2      | 0.9783 (honest)         | —               | archived |
| v3      | 0.9848 (honest)         | 0.9759          | archived |
| v4      | 0.9845 (honest)         | 0.9845          | champion |

Wave 20 attacked the A1 (dormant-then-large) blind spot — recall 0.367,
evasion 0.969 under v3 — on two fronts, without inflating false
positives on legitimate reactivations:

1. **Dormancy-shape features** (`pfa_ml/features.py`, tabular indices
   20-26, append-only after the frozen 0..19): days-since-last-
   contribution, pre-dormancy contribution regularity (CV of inter-
   contribution gaps), dormancy-depth × amount interaction, prior-max
   vs current amount ratio, channel consistency vs history,
   beneficiary-change proximity (days), account age at strike. All are
   pure functions of (txn, history) — no label leakage (asserted in
   `tests/test_dormancy.py`). `feature_version_hash()` now hashes the
   encoder SOURCE, so any encoding change bumps the recorded version
   automatically. Older artifacts stay loadable
   (`FraudFusion.from_state_dict` infers tabular width from the
   checkpoint) and the gate scores an older champion on the matching
   prefix of the wider window.
2. **Generator realism** (`pfa_ml/synthgen.py`): A1 victims get an
   irregular pre-dormancy remittance cadence, ~65% of A1 episodes carry
   a beneficiary-change precursor 1-25 days before the strike (labelled
   fraud, like A5's), and the strike usually flips to an unused channel;
   H2c retirees get STAGED drains (a smaller second draw 5-20 days
   after the first), channel-consistent withdrawals, and a rarer
   (~15%), more distant (15-80 day) legit beneficiary update. Overlap
   is deliberately preserved — band tests in `tests/test_dormancy.py`
   assert no single feature separates A1 from H2c near-perfectly, and
   hard-negative txns now carry an `hn_kind` ground-truth tag
   (evaluation metadata only; encoders never read it).

v4 metrics (chosen threshold 0.2936): precision 0.3758 (v3: 0.3705 —
no FP inflation), recall 0.9365. Per-archetype recall [Wilson 95% CI]:
**A1 0.804 [0.668, 0.894]** (v3 same-window Wilson LB was 0.209 — the
gate's archetype guard recorded a +0.46 LB swing, by far the largest
change), A2 0.943 [0.846, 0.981], A3 1.0, A4 1.0, A5 1.0. Gate: AUC
+0.0086 ≥ 0.005 same-window AND no archetype Wilson-LB regression
> 0.10 — promoted. Gate record in `models/continuous_log.jsonl`.

Adversarial evasion (refreshed `models/adversarial_report.json`,
attack set from the Wave-20 generator — not strictly comparable with
v3's old-generator report): **A1 evasion 0.636** (v3: 0.969 — the
targeted hardening worked; amount_split 0.42 and combined 0.64 are the
residual surface), A5 0.333 (v3: 0.472), A3 1.0 via geo_mask and A4
1.0 via channel_flip (unchanged weak surface, out of Wave-20 scope),
A2 0.571 (v3: 0.113 — worse, driven by the higher operating threshold
0.2936 vs 0.2088 and the new attack set; A2's same-window validation
recall stayed inside the gate band). Overall 0.674 (v3: 0.627).
Honest caveat: part of the A1 gain comes from the generator giving A1
episodes more detectable surface (beneficiary-change precursors that
mutations do not erase), not purely from model/features. Data source:
synthetic (PG unreachable from the training harness; tagged
`data_source` in meta).

## Quick start

    pip install -r ml/requirements.txt
    python -m pfa_ml.synthgen --out /tmp/pfa-data --members 2000 --months 18
    python -m pfa_ml.train --data /tmp/pfa-data --epochs 5
    python -m pfa_ml.serve --port 8077
    python -m pfa_ml.continuous --dsn postgres://... --interval 3600

## Design constraints

- CPU-only inference: all models < 1M params, fp32, torch.set_num_threads(4)
- Integer-kobo amounts at the edge; features normalized inside the encoder
- Fail-closed: serve returns `degraded: true` when no champion is registered;
  the Go mlscore client then falls back to the rules engine (internal/fraud)
- Every training run records: dataset hash, code version, metrics, artifact path

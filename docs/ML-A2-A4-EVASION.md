# A2/A3/A4 evasion surface — diagnosis and Wave-21 remediation

Wave 21 ML-track work item: diagnose the v4 A2 evasion regression, close the
generator-given evasion surface for A2/A3/A4, retrain, and gate honestly.
**Outcome: v5 challenger FAILED the promotion gate (A5 regression); v4 remains
champion.** All numbers below are reproducible from `ml/models/registry.json`,
`ml/models/adversarial_report.json`, and `ml/models/continuous_log.jsonl`.

## 1. Diagnosis — why did A2 evasion regress v3 (0.1132) -> v4 (0.5714)?

Evaluated on a fixed attack set (synthgen seed 4242, 800 members, 10 months —
the same parameters the adversarial report uses). The A2 `throttle` mutation
pushes the transaction one day out so the 60-minute velocity window (tabular
idx 3) no longer links it to the burst.

Throttled-A2 evasion, crossing models and thresholds:

| model \ threshold | v3 thr (0.2088) | v4 thr (0.2936) |
|---|---|---|
| v3 model (20-dim) | 0.1746 | 0.2540 |
| v4 model (27-dim) | 0.4286 | **0.5556** |

Decomposition of the +0.38 regression:

- **Model score-distribution shift: ~2/3 (+0.254 at fixed threshold).**
  The v4 model scores throttled A2 far lower than v3 did (median 0.241 vs
  0.636). The Wave-20 dormancy features reweighted the tabular tower; A2
  detection ended up leaning almost entirely on the 60-minute velocity
  feature (idx 3), which the throttle attack zeroes exactly (mean idx-3
  value 0.353 -> 0.000).
- **Threshold rise: ~1/3 (+0.127 on the same v4 model).** The operating
  threshold rose 0.2088 -> 0.2936 between v3 and v4; both values are the
  MCMC posterior mean (see §2).

Structural factor (generator-given): the pre-Wave-21 A2 burst was one fixed
channel (`mobile`) on the victim's own device at a fixed 0.3x salary with
2–8 minute spacing, so "velocity within 60 min" was the ONLY learnable A2
signal — and first-in-burst transactions have no burst in their history at
all (only 40% are caught at the v4 threshold, vs 100% from burst position 3
onward).

## 2. Threshold policy — the cost model is NOT the culprit

`ml/pfa_ml/threshold_policy.py` cost model (unchanged anchors):
cost_fp = 50,000 kobo (₦500/alert: 15 min at ₦2,000/h loaded analyst),
cost_fn = 72,000,000 kobo (₦900k expected loss, 20% recovery).

Findings on the v4 validation window:

- The cost-optimal threshold was **0.0069** — far BELOW the MCMC threshold
  0.2936. Under the `max(mcmc, cost)` policy the cost model is **non-binding**;
  it can only raise the threshold, and it never had the chance. The binding
  input to the A2 regression is the MCMC posterior mean, which drifted up
  between the v3 and v4 training windows.
- The flat ₦900k FN anchor OVERSTATES the per-transaction loss of A2-style
  micro-drains (~0.3x monthly salary ≈ ₦90–130k each vs A1/A5 drains near
  ₦900k). Overstating FN cost biases the cost-optimal threshold DOWN, i.e.
  the cost model if anything over-penalizes MISSING A2 fraud, never
  flagging it. **No cost-input change is justified on the evidence, and
  none was made** — tuning the anchors to move a threshold the max() policy
  already overrides would be exactly the threshold-hacking this item warns
  against.
- For the record: expected cost at the chosen v4 operating point is
  ₦1.214bn/10k txns vs ₦50.2m/10k at the cost-optimal point (24x), driven by
  16.6 missed fraud/10k. The Wave-19 design note already flags this: with a
  ~1440:1 FN:FP asymmetry the Bayesian calibration dominates the policy, and
  the precision/alert-load question is an analyst-workflow issue, not a
  threshold mis-calibration.

## 3. Remediation implemented (Wave 21)

Generator realism (`ml/pfa_ml/synthgen.py`) — the evasion surface that was
generator-given:

- **A2**: burst now hops channels (mobile/web/ussd, 55/25/20) and cycles
  devices (victim device + 1–2 ring devices), amounts 0.15–0.45x salary,
  spacing 1–15 min. Previously: fixed `mobile`, own device, fixed amount.
- **A3**: gap between the home-state inquiry and the far-state withdrawal
  varies (20–120 min), withdrawal channel varies (mobile/web), ~25% use a
  fresh ring device. Previously: clockwork 45-min, mobile-only, own device.
- **A4**: withdrawal time varies (08:00–20:00), amount 1.5–4.0x salary, ~30%
  route via web/ussd on the agent's handset. Previously: fixed 10:00,
  `agent` channel only, fixed 2.0x.
- **H8** (legit payday burst): ~40% of bursts now legitimately span channels,
  so burst channel diversity stays an honest OVERLAP with A2 instead of a
  free separator.

Features (`ml/pfa_ml/features.py`), strictly append-only at idx 27–30
(TABULAR_DIM 27 -> 31; `feature_version_hash` auto-bumped from v4's recorded
`a8117d88a37a`; older champions keep scoring on the prefix — enforced in
`continuous._champion_window_scores`, `adversarial.score_sample`, and
`serve./score`):

- idx 27 `velocity_24h`: trailing-24h (cross-day) txn count, /12 — the
  +1-day throttle cannot escape it.
- idx 28 `burst_channel_div`: distinct channels in the 24h window incl.
  current txn, /3.
- idx 29 `burst_device_div`: distinct devices in the 24h window incl.
  current txn, /2.
- idx 30 `rapid_state_move`: 1.0 iff any history txn within 6h is in a
  different state (impossible-travel proxy for A3).

## 4. v5 challenger and the gate

`pfa_ml.continuous.cycle` (8 epochs, fresh synthetic dataset via the
production path) trained v5 and ran the full gate on the same validation
window:

- AUC gate: **PASS** — challenger 0.9842 vs champion (prefix-scored) 0.9774
  (+0.0068 ≥ +0.005).
- Archetype Wilson-LB guard: **FAIL on A5** — challenger LB 0.6269 vs
  champion LB 0.8865 (delta −0.2596 < −0.10). A1/A2/A3/A4 all improved
  (+0.17/+0.34/+0.26/+0.16 LB deltas).
- Decision: **v5 registered as challenger, v4 retained as champion.**
  Registry consistent (exactly one champion: v4; v3 archived).

Adversarial suite on the same attack set (seed 4242) — before = v4 champion,
after = v5 challenger (NOT promoted):

| archetype | evasion v4 | evasion v5 | recall v4 | recall v5 |
|---|---|---|---|---|
| A1 | 0.667 | 0.722 | 0.704 | 0.463 |
| A2 | **0.833** | **0.533** | 0.400 | 0.733 |
| A3 | 1.000 | 1.000 | 0.559 | 0.853 |
| A4 | 0.967 | 1.000 | 0.567 | 0.367 |
| A5 | 0.444 | 0.806 | 0.917 | 0.194 |
| overall | 0.771 | 0.766 | — | — |

(The "before" numbers moved vs the Wave-20 report because the ATTACK SET is
now generated by the realistic Wave-21 generator — v4, trained on the old
distribution, is exposed as overfit to the old A2/A3/A4 artifacts. That
exposure is itself the diagnosis confirmed end-to-end.)

## 5. Honest attribution and remaining work

- **Generator-given vs model learning.** The A2/A3/A4 evasion surface was
  substantially generator-given: the model learned the generator's
  incidental constants (fixed channel, fixed minute, fixed amount, own
  device) rather than the archetype. Making the generator realistic
  immediately exposed v4 (A2 recall 0.81 -> 0.40 on the new attack set with
  NO model change). Wave-21 features add signal the old generator could not
  express (throttle-robust velocity, channel/device diversity); v5's A2/A3
  gains on the attack set are real learning on the new distribution.
- **Why v5 failed.** The Wave-21 features are IDENTICAL for A5 and its hard
  negative H9 (both are a beneficiary_change + withdrawal within the hour on
  one device/channel), so they added no separating signal for A5 while
  shifting the tabular tower's capacity; v5's A5 recall collapsed on both
  the gate window (Wilson-LB −0.26) and the attack set (0.92 -> 0.19). The
  gate did its job. A5-respecting remediation landed in Wave 24 —
  device-familiarity features at idx 31–32, v6 challenger (A5 gate
  PASS, AUC gate FAIL; v4 still champion) — see docs/ML-A5-H9.md.
- **A3 geo_mask evasion (1.0) is irreducible per-transaction.** Masking the
  geo signal converts A3 into exactly H7 (legit travel); only graph/IP
  context outside `(txn, history)` could separate them. `rapid_state_move`
  cut the timing-jitter evasion (0.56 -> 0.18) but the masked variant stays
  an honest blind spot.
- **A4 device_reuse** evasion remains high for both models (v4 0.63, v5
  0.87): the shared-agent-device signal lives in the GNN embedding, which
  the production cold-start scoring path zeroes — a known serving-gap, not
  a model gap.
- Threshold policy and cost anchors were reviewed and deliberately left
  unchanged (§2).

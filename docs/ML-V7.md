# ML v7 — A5-vs-H9 decision boundary: options evaluated, what shipped, gate outcome

Wave 27 ML-track work item: attack the A5-vs-H9 decision boundary
model-side (docs/ML-A5-H9.md §6 left it as a MODEL problem), train a v7
challenger through the production `continuous.cycle`, and run the FULL
promotion gate with live serving embeddings. **Outcome: v7 PASSES the
same-window cycle gate (AUC +0.0051, archetype guard clean) but FAILS
the live-embedding gate on A5 (Wilson-LB delta −0.2778 < −0.10) despite
passing the AUC bar (+0.0107). v4 remains champion; v7 is registered as
challenger.** This is the third consecutive challenger (after v5 and
v6) to fail the A5 guard honestly. All numbers are reproducible from
`ml/models/registry.json`, `ml/models/graph_context_eval.json`
(`python3 -m pfa_ml.graph_eval`), `ml/models/adversarial_report.json`,
and `ml/models/continuous_log.jsonl` (wave27-live-gate-correction
record).

## 1. Options evaluated — what the data supports

The tension (docs/ML-A5-H9.md §1, §6): A5-ring fraud and H9 legit
drains are per-transaction IDENTICAL by generator construction; only
cross-member device sharing separates them, and v4's A5 dominance is
bought by flagging 83.8% of H9. Measured on the Wave-21 attack set
(seed 4242, 800 members, 10 months; 36 A5 txns = 22 ring + 14
own-device, 148 H9 txns):

### (b) A5-vs-H9 specialist head — REJECTED on measurement

A binary expert for the overlap band, gated by the fusion score, can
only express what its inputs express. 5-fold CV logistic on the band
(A5=1 vs H9=0):

| input | band AUC | A5 recall @ ~15% H9 FP |
|---|---|---|
| tabular 33-dim | 0.766 | 0.528 |
| tabular + live GNN embedding | 0.768 | 0.528 |
| Wave-24 features only (idx 31–32) | 0.675 | 0.472 |
| live GNN embedding only | 0.666 | 0.361 |

Best single features are idx 31 `device_tenure` (0.890) and idx 32
(0.858) — they carry the own-device 40% but score 0 on ring txns by
design. A specialist head tops out at ~0.77 band AUC: nowhere near the
~0.90 A5 recall the Wilson-LB guard needs (v4 LB 0.8333 − 0.10 →
challenger LB ≥ 0.7333 ⇒ ≥27/30 at n=30). Rejected.

### Structural ceiling check — the ring signal EXISTS in the graph

The raw structural feature "member-count of the current device" (what
`pfa_ml.graph_index.device_sharing` serves at /score time) scores AUC
0.883 on the band and **0.932 on A5-ring vs H9**. So the graph
structure carries the signal; the question is whether the GNN tower
extracts it inductively. Measured: it does not — member embeddings from
the registered GNN carry band AUC 0.666, and a GNN trained
transductively on the full attack window carries only 0.578 (ring vs
H9: 0.483). A device-level auxiliary supervision variant (the existing
`member_head` applied to device nodes with device-risk labels — no
architecture change, old artifacts stay loadable) was trained and
measured: band AUC 0.537–0.541, and even the DEVICE nodes themselves
classify at only 0.565–0.58 AUC. Two-layer mean-aggregation GraphSAGE
with 7-dim node features cannot isolate ring devices: their
neighbourhoods are ordinary-looking members, and the degree difference
(ring ≈ 3 members vs churn/family ≈ 1–2) is diluted by mean aggregation
plus the H3-family / H4-agent-sharing confounds. **The residual A5-ring
surface is a GNN-representation problem, and neither per-transaction
features nor the current tower close it. REJECTED on measurement.**

### (c) sequence-window extension on the GRU — REJECTED by construction

A5 and H9 emit the IDENTICAL two-event sequence (beneficiary_change at
minute 200, withdrawal at minute 260, same day, same device, web) over
the same normal contribution history. Measured: logistic over the raw
GRU input tensor on A5-ring vs H9 gives AUC 0.516 — chance. Extending
SEQ_LEN adds no discriminant.

### (d) per-archetype operating points — REJECTED on policy discipline

Archetypes are unknown at scoring time, so a "per-archetype threshold"
is really a per-SHAPE threshold on the bc→withdrawal band — and the
sweep shows what that buys (v6, live embeddings, attack set):

| threshold | A5 recall | H9 FP |
|---|---|---|
| 0.2936 (v4's) | 0.667 | 0.500 |
| 0.2244 (v6's, MCMC) | 0.750 | 0.534 |
| 0.15 | 0.833 | 0.635 |
| 0.10 | 0.944 | 0.777 |
| 0.0367 (v6 cost-optimal) | 1.000 | 1.000 |

Every threshold that meets the A5 gate re-buys the recall at v4-level
H9 false positives — the exact strategy the gate exists to block.
`threshold_policy.py` (max(mcmc, cost); a floor may only RAISE) is the
documented discipline and no cost justification exists for loosening
it: rejected.

### (a) graph-context-aware training — SHIPPED as v7

Wave 26 measured the train/serve skew as real but small (same window:
out-of-fold 0.7222 vs live 0.7500 A5 recall). It is the only option
that is honest, production-faithful, and non-zero: pre-Wave-27 the GNN
tower was trained on the full-window graph and the fusion trained on
transductive out-of-fold embeddings of that same graph, while serving
applies the registered `gnn.pt` inductively to the live graph
(`pfa_ml.graph_index`). v7 (`pfa_ml.train`) eliminates the skew:

- the registered GNN is trained on the TRAIN-window graph only
  (transactions before the chronological 80% cut) — the model serving
  would actually have had when the window began;
- training-row embeddings stay leak-free out-of-fold, but each fold
  model is applied INDUCTIVELY to the full-window graph
  (`out_of_fold_embeddings(..., embed_graph=...)`);
- validation-row embeddings come from the full train-window model
  applied inductively (`inductive_embeddings`) — leak-free by
  construction, because val-window labels never enter GNN supervision
  (asserted in `tests/test_ml.py::TestWave27GraphContextTraining`).

Recorded in each artifact as `gnn_embedding_mode:
"train-window-inductive"`.

## 2. v7 — production cycle and both gates

`python3 -m pfa_ml.continuous --once --epochs 8` (fresh synthetic
dataset, production path, seed from wall clock; gnn_val_auc 0.2952,
fusion_val_auc 0.9836, threshold 0.3285 — MCMC binding, cost 0.0020
non-binding, same policy shape as v4–v6).

**Same-window cycle gate: PASS** — champion v4 prefix-scored window AUC
0.9785 vs v7 0.9836 → +0.0051 ≥ +0.005; archetype guard clean on all
five archetypes (A5 delta −0.0532; v7 train-window A5 recall 0.9667, LB
0.8333). The cycle auto-promoted v7 and refreshed the adversarial
report for it.

**Live-embedding gate (`graph_eval`, attack set seed 4242, disjoint
graph, each model on its own registered gnn.pt): FAIL on A5.**

| metric | v4 champion | v7 challenger |
|---|---|---|
| val AUC (live) | 0.9692 | **0.9799** |
| A5 recall (live) | **0.9167** | 0.6944 |
| A5-ring recall (live) | **0.9545** | 0.5000 |
| H9 FP rate (live) | 0.8378 | **0.3986** |

Gate: AUC gain **+0.0107 ≥ +0.005 PASS**; archetype Wilson-LB guard —
A1 −0.0235, A2 +0.4089, A3 +0.1987, A4 +0.0631 all inside the band,
**A5 −0.2778 < −0.10 FAIL** (v7 LB 0.5555 vs v4 LB 0.8333).

**Decision: NO promotion.** Per the gate protocol the registry was
corrected after the cycle's auto-promotion: **v4 champion, v7
challenger, v3 archived** (v6 loses the challenger slot per the
production convention that the newest challenger holds it; v6 remains
registered with full metrics). The correction, both gate records, and
the stage change are appended to `continuous_log.jsonl`
(wave27-live-gate-correction). The adversarial report was refreshed for
the resulting champion (v4), matching `continuous.py` semantics.

## 3. Before/after — adversarial suite (seed 4242, live embeddings)

before = v4 champion (27-dim prefix), after = v7 challenger (33-dim,
NOT promoted). Evasion = best mutation success rate; recall = fraction
of the archetype's txns scoring ≥ threshold.

| archetype | evasion v4 | evasion v7 | recall v4 | recall v7 |
|---|---|---|---|---|
| A1 | 0.667 | 0.611 | 0.704 | 0.611 |
| A2 | 0.833 | **0.200** | 0.400 | **0.883** |
| A3 | 1.000 | 0.706 | 0.559 | 0.706 |
| A4 | 0.967 | 0.967 | 0.567 | 0.633 |
| A5 | 0.444 | **0.389** | **0.917** | 0.694 |
| overall | 0.771 | **0.523** | — | — |

A5 mutation detail (v7): channel_flip 0.389, device_reuse **0.028**
(the Wave-24 device-familiarity features make device_reuse nearly
useless as an evasion — v6 was 0.361), amount_scale 0.278, combined
0.250.

## 4. Honest attribution

- **What won:** skew elimination is architecturally correct and v7's
  numbers confirm the win condition of the *precision* side — H9 FP
  0.3986 is the best of any candidate so far (v6: 0.5338, v4: 0.8378)
  while overall live AUC rose to 0.9799. v7 also inherits v6's A2/A3
  gains and nearly eliminates the device_reuse evasion on A5.
- **What lost and why:** the A5-ring surface did not move — 0.500 live
  (v6: 0.5909; even the in-window transductive ceiling measured in §1
  is ~0.58 band AUC). The binding constraint is the GNN tower's
  inductive ring representation on a disjoint graph, not train/serve
  skew, not threshold choice, and not per-transaction features. v7's
  registered GNN was also weak this seed (gnn_val_auc 0.2952), which
  the report shows rather than hides.
- **The gate did its job a fourth time.** The cycle gate passed and
  auto-promoted; the live gate caught the A5 Wilson-LB regression and
  the correction restored v4. Two independent gates, one honest
  outcome.
- **What would actually move A5-ring:** a graph tower that represents
  device-sharing structure inductively (attention over device
  neighbourhoods, device-degree-aware message passing, or a serving
  feature derived from `graph_index.device_sharing` — the raw signal
  measures AUC 0.932 on A5-ring vs H9 but was kept out of the
  per-transaction encoder by the Wave-24 purity contract). Any future
  challenger buying A5 recall via H9 false positives will be caught by
  the `h9_fp_rate` surface in `graph_context_eval.json`.
- Threshold policy and cost anchors unchanged (v7: mcmc 0.3285 binding,
  cost 0.0020 non-binding). Feature encoder untouched — no
  feature-version bump (v7 keeps the 33-dim Wave-24 layout).

## 5. Reproduction

- Suite: 112 tests green (`python3 -m unittest discover -s tests -p
  'test_*.py'` from `ml/`), including the Wave-27 leak-freedom and
  inductive-embedding tests.
- Live gate: `python3 -m pfa_ml.graph_eval` →
  `ml/models/graph_context_eval.json` (champion v4 vs challenger v7,
  decision `promote: false`, reason `archetype regression on ['A5']`).
- Registry: exactly one champion (v4); challenger v7; archived v3.

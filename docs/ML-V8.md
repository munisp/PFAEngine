# ML v8 — GNN-representation candidates for the A5-ring gap; PG graph backfill

Wave 28 (FINAL batch) ML-track items: (1) PG-mode graph backfill with
device edges (unblocked by Wave 27's `device_id` capture, migration
0042), and (2) attack the A5-ring residual as the GNN-REPRESENTATION
problem Wave 27 proved it to be (docs/ML-V7.md §1: the raw structural
signal measures AUC 0.932 on A5-ring vs H9, but the 2-layer
mean-aggregation GraphSAGE cannot carry it inductively).

**Outcome: the representation fix WORKS structurally (best tower lifts
the inductive A5-ring embedding band AUC 0.42 → 0.68, and v8 is the
first challenger to reach live A5-ring recall 1.0) but v8 FAILS the
live promotion gate (AUC −0.0025 < +0.005 min gain; A4 Wilson-LB
regression −0.2254; its A5 recall is bought at H9 FP 1.0 — the exact
strategy the gate exists to block). v4 remains champion (fifth honest
challenger failure); v8 is registered as challenger.** All numbers are
reproducible from `ml/models/registry.json`,
`ml/models/gnn_repr_ablation.json` (`python3 -m pfa_ml.repr_ablation`),
`ml/models/pg_graph_backfill.json`, `ml/models/graph_context_eval.json`
(`python3 -m pfa_ml.graph_eval`), and `ml/models/continuous_log.jsonl`
(wave28-live-gate-correction / wave28-live-gate records).

## 1. PG-mode graph backfill (device edges)

The shared PG15 (86 tables through migration 0042) was empty of business
data, so the backfill was measured against a small honest fixture seeded
in a scratch tenant `wave28ml-fixture` and cleaned up afterwards (0
rows remain). Fixture kept production semantics exactly: 60
persons/accounts, 600 remittance contributions (device context does not
exist on that stream — honestly NULL), 120 instant rail top-ups + 20
micropension withdrawals with opaque client device ids (~15% fail-open
NULL), 4 shared "ring" devices (3 members each), and matching
`member_device` first-seen registry rows.

Extraction via the production path (`pfa_ml.extract.EXTRACTION_SQL`,
the Wave-27 UNION of contribution + instant_topup +
micropension_withdrawal) — full numbers in
`ml/models/pg_graph_backfill.json`:

| measure | value |
|---|---|
| transactions rows extracted | 740 (600 contribution / 120 topup / 20 withdrawal) |
| rows carrying device_id | **125** (106 topup + 19 withdrawal; 0 contribution — by design) |
| unique devices | 52 |
| member-device edges in `graph_index` | 60 unique pairs |
| shared devices (≥2 members) found | 4 — exactly the 4 seeded ring devices (3 members each) |
| member nodes | 120 (60 dimension rows keyed `rsa_account.id` + 60 person-id nodes) |
| device-edge member ids joined to member dimension | **0 / 60** |

The serving pipeline serves with the new edges end-to-end:
`GraphContextIndex.from_data_dir` on the PG parquet builds real
member↔device edges, `device_sharing` finds every seeded ring device,
and live embeddings compute through both the legacy (7-dim) and the
Wave-28 structural (10-dim) tower.

**Honest ID caveat (Wave 27's, now quantified):**
`instant_topup.member_id` / `micropension_withdrawal.person_id` are
person ids while `members.parquet` keys `rsa_account.id`, so 0 of 60
device-edge member ids join the member dimension. Edges form on
person-id nodes with no member attributes. Consequences for the
Wave-28 structural features: the purely topological column (idx 9
member max-device-sharing) computes fine on PG data (60 non-zero, max
0.3965 = log1p(3)/log1p(32)), while the attribute-join columns (idx 7/8
employer diversity / homogeneity) honestly read 0 on those nodes.
Closing the person-id↔account-id join is an extract/data-model item,
not a model item. Contribution rows carry `rsa_pin` and no device by
design — they never form device edges.

## 2. v8 — GNN-representation candidates

Candidates (all in `pfa_ml/models/gnn.py`, legacy artifacts untouched —
`load_gnn` infers architecture from the checkpoint, mirroring
`FraudFusion.from_state_dict`):

- **(a) multi-pooling** `SAGELayerMP`: neighbourhood aggregation =
  concat(mean, max, sum). Mean divides degree magnitude away; sum keeps
  it (a ring device's 3-member neighbourhood no longer averages like an
  own device's 1-member one).
- **(b) attention** `SAGELayerAttn`: GAT-style single-head attention
  (learned neighbour weighting instead of uniform mean).
- **(c) structural node features** (`feat_mode="struct"`, 10 dims):
  idx 7 device employer-diversity, idx 8 device neighbour homogeneity
  (the ring-vs-H3-family/H4-agent confound separator), idx 9 member
  max-device-sharing (the raw 0.932 signal, at the member node's own
  input). Computed in `FraudGraph.from_records` — one shared
  construction for train and serve, fully inductive. Device identity
  uses the txn-device set, not id prefixes (PG device ids are opaque
  tokens).
- **(d) JumpingKnowledge** (`jk=True`): concat both layer outputs,
  projected back to 32 dims — early-layer degree signal is not diluted
  by the second aggregation pass.

### Ablation — seed-4242 attack set, train-window GNN, inductive
full-window embeddings (Wave-27 protocol), mean of 3 init seeds
(4242/7/99; band support: 11 A5-ring / 7 A5-own / 74 H9 members).
`emb` = 5-fold CV logistic over member embeddings; `head` = the tower's
own member_head. Control: raw idx-9 signal = **0.9287** on A5-ring.

| arch | gnn val AUC | head ring | emb ring | emb A5-all | emb A5-own |
|---|---|---|---|---|---|
| sage (legacy control) | 0.6886 | 0.4087 | 0.4247 | 0.4449 | 0.4485 |
| sage_mps (a) | 0.6606 | 0.4607 | 0.6122 | 0.6819 | 0.7986 |
| sage_attn (b) | 0.6249 | 0.5053 | 0.4185 | 0.4492 | 0.4575 |
| sage_struct (c) | 0.7084 | 0.5016 | 0.5737 | 0.5195 | 0.4646 |
| **sage_mps_struct (a+c)** | 0.6800 | 0.4501 | **0.6830** | **0.7503** | 0.8140 |
| sage_attn_struct (b+c) | 0.6848 | 0.4595 | 0.5717 | 0.5253 | 0.4813 |
| sage_struct_jk (c+d) | 0.6955 | 0.3624 | 0.4988 | 0.5155 | 0.4794 |
| sage_mps_struct_jk (a+c+d) | 0.6512 | 0.4095 | 0.6757 | 0.6917 | 0.7857 |
| sage_attn_struct_jk (b+c+d) | 0.6847 | 0.4775 | 0.5119 | 0.5138 | 0.4434 |

Read: multi-pooling (a) is the largest single gain (+0.19 ring AUC),
structural features (c) add on top, attention (b) never helps, and JK
(d) adds nothing over (a+c) within noise. **Winner: `sage_mps_struct`**
— now `DEFAULT_ARCH` for new training runs; every older artifact stays
loadable via `load_gnn` (registry discipline: exactly one champion,
old towers never break).

### Gate-fidelity fix shipped with v8

The v8 cycle exposed a real bug: with a heterogeneous tower,
`continuous._champion_window_scores` scored the champion on the
CHALLENGER tower's embedding array — the champion's fusion was trained
on its own tower's distribution, so its per-archetype recall collapsed
to ~0 and the same-window gate auto-promoted v8 on a meaningless
comparison. Fix: the champion is now re-scored with embeddings from its
OWN registered `gnn.pt` applied inductively to the window graph (the
same computation as the serving index and `graph_eval`), threaded via
`val["members"]`. Test: `test_dormancy.py::
test_champion_window_scores_uses_own_gnn`. Fair same-window numbers on
v8's actual window: champion v4 **0.9780** vs v8 0.9756 → **−0.0024,
below the +0.005 bar — v8 would NOT have promoted under the fixed
gate** (logged as wave28-live-gate-correction).

### v8 — production cycle and the FULL live gate

`python3 -m pfa_ml.continuous --once --epochs 8` (fresh synthetic
dataset, production path; gnn_val_auc 0.5554, fusion_val_auc 0.9756,
threshold 0.2225 MCMC binding, cost 0.0001 non-binding; `gnn_arch:
sage_mps_struct`, `gnn_feat_mode: struct`).

Live gate (`graph_eval`, seed 4242 attack set, disjoint graph, each
model on its own registered `gnn.pt`):

| metric (live) | v4 champion | v8 challenger |
|---|---|---|
| val AUC | **0.9692** | 0.9667 |
| A5 recall | 0.9167 | **1.0** |
| A5-ring recall | 0.9545 | **1.0** |
| H9 FP rate | **0.8378** | 1.0 |

Gate: AUC gain **−0.0025 < +0.005 FAIL**; archetype Wilson-LB guard —
A1 −0.0466, A2 +0.4089, A3 +0.4413, A5 **+0.0532** inside the band,
**A4 −0.2254 < −0.10 FAIL**. Decision: **NO promotion — v4 champion,
v8 challenger** (registry corrected via production `Registry.promote`
paths; adversarial report refreshed for the resulting champion v4).

## 3. Honest attribution

- **The representation hypothesis is confirmed.** Wave 27 said the
  residual A5-ring gap was a GNN-representation problem: the
  multi-pooling+structural tower lifts the inductive ring band AUC from
  0.42 (legacy) to 0.68, and v8's live A5-ring recall reached 1.0 — the
  first challenger to catch the ENTIRE ring (v6: 0.5909, v7: 0.5000).
- **But the tower carrying the signal is not the same as the model
  using it well.** v8's fusion used the ring signal indiscriminately:
  H9 FP 1.0 — it flags every hard negative too, and its overall live
  AUC did not beat the champion. This is the v4 strategy (0.8378 H9 FP)
  taken further, and the gate correctly refuses it — the `h9_fp_rate`
  surface exists for exactly this. v8's A5 Wilson-LB beat the
  champion's (+0.0532) honestly; AUC (−0.0025) and A4 (−0.2254) did
  the blocking.
- **The gate did its job a fifth time**, and this time the interesting
  failure is A4, not A5: v8's ring-sensitivity does not transfer to A4
  agent bust-outs (A4 LB 0.1666 vs v4's 0.392) — struct-mode device
  features sharpen device sharing but the A4 surface lives on agent
  nodes, not ring devices.
- **No gate shopping:** v8 was trained once through the unmodified
  production cycle (one seed) and reported as measured. What would move
  the needle next: a fusion/threshold that exploits the now-available
  ring signal at v7-level H9 precision (v7: 0.3986) rather than v4-level
  — e.g. training the fusion on inductive embeddings from the NEW tower
  for MORE epochs, or the extract-side person-id↔account-id join that
  makes the structural features fire on PG data.
- Threshold policy and cost anchors unchanged (v8: mcmc 0.2225 binding,
  cost 0.0001 non-binding). Feature encoder untouched — no
  feature-version bump (33-dim Wave-24 layout kept; the change is in
  the graph tower, recorded as `gnn_arch` / `gnn_feat_mode` in every
  new artifact's metrics).

## 4. Reproduction

- Suite: 128 tests green (`python3 -m unittest discover -s tests -p
  'test_*.py'` from `ml/`), including `tests/test_gnn_repr.py` (12 —
  layers, structural features, load_gnn round-trip, train/serve
  feat_mode consistency) and the champion-own-gnn gate test.
- Ablation: `python3 -m pfa_ml.repr_ablation --out
  ml/models/gnn_repr_ablation.json`.
- Live gate: `python3 -m pfa_ml.graph_eval` →
  `ml/models/graph_context_eval.json` (champion v4 vs challenger v8,
  `promote: false`, `AUC gain below min_gain`).
- Backfill: `ml/models/pg_graph_backfill.json` (fixture tenant
  `wave28ml-fixture`, seeded and cleaned up; 0 rows remain).
- Registry: exactly one champion (**v4**); challenger **v8**; archived
  v3. v5/v6/v7 remain registered with full metrics, no stage.

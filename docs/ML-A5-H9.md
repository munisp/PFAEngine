# A5/H9 evasion surface — diagnosis and Wave-24 remediation

Wave 24 ML-track work item: remediate the v5 A5 collapse (see
docs/ML-A2-A4-EVASION.md §4–5) with A5/H9-respecting features, retrain,
and gate honestly. **Outcome: the Wave-24 A5 remediation WORKED (A5
Wilson-LB delta −0.0997, inside the −0.10 band, vs v5's −0.2596) but the
v6 challenger FAILED the AUC gate (+0.0033 < +0.005 min gain). v4 remains
champion; v6 is registered as challenger.** All numbers are reproducible
from `ml/models/registry.json`, `ml/models/adversarial_report.json`, and
`ml/models/continuous_log.jsonl`.

## 1. Diagnosis — what actually separates A5 from H9?

Generator ground truth (`ml/pfa_ml/synthgen.py`):

- **A5 account takeover**: `beneficiary_change` (web, minute 200) then
  `withdrawal` of exactly 3.0× salary (web, minute 260), same day, same
  state, same device. Device: fraud-RING device 60% of episodes
  (`dev-ring-*`, shared across victim members), the victim's OWN device
  40%.
- **H9 hard negative** (legit beneficiary update after moving banks):
  the IDENTICAL sequence — `beneficiary_change` (web, minute 200) then
  `withdrawal` of 1.0–4.0× salary (web, minute 260), same day, same
  state — on a device first seen that day (`dev-m<id>-new`).

Measured on the Wave-21 attack set (seed 4242, 800 members, 10 months;
36 A5 txns / 148 H9 txns), checking every candidate surface:

| candidate surface | A5 | H9 | separating? |
|---|---|---|---|
| timing (minutes 200→260, same day) | fixed | fixed | **NO — identical** |
| channel | always web | always web | **NO** |
| state movement | none | none | **NO** |
| sequence shape (GRU input) | contributions → bc → withdrawal | identical | **NO** |
| amounts | exactly 3.0× salary | U(1.0, 4.0)× salary | weak overlap; the fixed 3.0× is a generator CONSTANT — exploiting it repeats the v4-overfit mistake (docs/ML-A2-A4-EVASION.md §5) |
| device familiarity | 40% of episodes on the victim's long-tenured own device | never (device always first seen same day) | **YES — tabular, honest** |
| device sharing across members | 60% on ring devices shared by victim members | never shared | **YES — but cross-member: only the GNN tower sees it** |

Single-feature A5-vs-H9 AUCs on the attack set confirm the deep overlap:
the best existing features are `acct_age` (0.834) and `hist_len` (0.784) —
both **assignment-window artifacts** (A5 episodes are injected in the
second half of the simulation, H9 from the first quarter on), not
behaviour. Everything behavioural sits at ≤0.66. `novel_dev` (idx 4)
even points the WRONG way (AUC 0.41: H9 is *always* device-novel, A5
only 60%), which is exactly what makes H9 "hard".

**Why v5 collapsed and v4 "worked":** scoring both models on the attack
set against H9 ground truth shows neither separated A5 from H9:

| model | A5 recall | H9 false-positive rate | A5-vs-H9 AUC |
|---|---|---|---|
| v4 (champion, 27-dim) | 0.9167 | **0.8378** | 0.616 |
| v5 (challenger, 31-dim) | 0.1944 | 0.0270 | 0.594 |
| v6 (challenger, 33-dim) | 0.6944 | 0.5068 | **0.685** |

v4's A5 recall was bought by flagging 84% of H9 too (a precision cost the
per-archetype-recall gate cannot see). v5's Wave-21 features are
identical for A5 and H9 and shifted the tabular tower's capacity toward
"bc→withdrawal on web ≈ H9 legit" — suppressing H9 false positives AND
A5 together. The gate correctly read that as an A5 collapse.

## 2. Remediation implemented (Wave 24)

The honest per-transaction discriminant is **device familiarity**, not
sequence shape (the GRU sees literally identical sequences) and not new
amount features (the 3.0× constant is generator-given). The ring-device
60% has no per-transaction signature at all — it is graph context
(device shared across victim members), which the gate window has via GNN
embeddings and the cold-start serving path zeroes (pre-existing,
documented serving gap).

Features (`ml/pfa_ml/features.py`), strictly append-only at idx 31–32
(TABULAR_DIM 31 → 33; `feature_version_hash` auto-bumped from v5's
recorded `26f490736479` to `18455cdcd676`; v4/v5 keep prefix-scoring —
enforced in `continuous._champion_window_scores`,
`adversarial.score_sample`, and `serve./score`):

- idx 31 `device_tenure`: days since the current device first appears in
  the member's history, capped /180 (0.0 = novel OR first seen today).
  A5-on-own-device strikes from a handset with months of tenure; H9's
  same-day "new" device scores 0 even on its withdrawal leg.
- idx 32 `familiar_dev_recent_bc`: 1.0 iff the device was first seen on
  a PRIOR day AND a `beneficiary_change` sits within the trailing 1440
  min. The A5 own-device takeover signature (credential-stuffing on the
  victim's recognised handset). The prior-day rule is what keeps H9 at
  0.0: H9's device is first seen by its own same-day
  beneficiary_change. H2c misfires are excluded by the 24h window (its
  legit change is 15–80 days out).

On generator ground truth: idx 32 fires on ~19% of A5 txns (the
withdrawal legs of the ~40% own-device episodes), 0.0% on H9, 0.0% on
A5's ring-device txns; idx 31 mean 0.378 (A5) vs 0.000 (H9). Band-
asserted in `tests/test_dormancy.py::TestWave24DeviceFeatures`.

No generator change was made: A5's fixed 3.0× and H9's overlap are the
intended hard-negative design (synthgen module docstring), and the
Wave-21 lesson is that generator constants must not become the model.

## 3. v6 challenger and the gate

`pfa_ml.continuous.cycle` (8 epochs, fresh synthetic dataset via the
production path) trained v6 and ran the full gate on the same validation
window (continuous_log.jsonl, ts 1798300662):

- Archetype Wilson-LB guard: **PASS on ALL archetypes** —
  A1 Δ−0.0438, A2 Δ+0.3817, A3 Δ+0.2958, A4 Δ+0.0465,
  **A5 Δ−0.0997** (challenger LB 0.7868 vs champion 0.8865; inside the
  −0.10 band — vs v5's −0.2596 FAIL). v6's gate-window A5 recall is
  0.9333 (28/30), up from v5's 0.80 (24/30).
- AUC gate: **FAIL** — challenger 0.9804 vs champion (prefix-scored)
  0.9771 → gain +0.0033 < +0.005 min gain.
- Decision: **v6 registered as challenger, v4 retained as champion.**
  Registry consistent (exactly one champion: v4; challenger: v6;
  archived: v3).

v6 was trained once, through the unmodified production cycle, and the
outcome is reported as measured — re-running the cycle until a seed
passes the AUC bar would be the same gate-shopping this programme
exists to prevent.

## 4. Before/after — adversarial suite (same attack set, seed 4242)

before = v4 champion (27-dim), after = v6 challenger (33-dim, NOT
promoted). Scoring uses the production cold-start path (zero GNN
embedding).

| archetype | evasion v4 | evasion v6 | recall v4 | recall v6 |
|---|---|---|---|---|
| A1 | 0.667 | 0.611 | 0.704 | 0.704 |
| A2 | **0.833** | **0.150** | 0.400 | **0.900** |
| A3 | 1.000 | 0.853 | 0.559 | 1.000 |
| A4 | 0.967 | 1.000 | 0.567 | 0.533 |
| A5 | 0.444 | **0.389** | 0.917 | 0.694 |
| overall | 0.771 | **0.537** | — | — |

A5 mutation detail (v6): channel_flip 0.389, device_reuse 0.361,
amount_scale 0.333, combined 0.361 (v5 was 0.72/0.64/0.81/0.39).

The A5 recall "drop" 0.917 → 0.694 vs v4 is NOT a regression in
separation: v4 achieved 0.917 only by flagging 83.8% of H9; v6 is the
first model whose A5-vs-H9 AUC actually improves (0.594/0.616 → 0.685)
while holding H9 false positives to 50.7%. The residual A5 evasion is
the ring-device 60% — per-transaction indistinguishable from H9 BY
GENERATOR DESIGN; only cross-member device sharing (GNN embedding)
separates it, and the cold-start scoring path zeroes embeddings.

## 5. Honest attribution and remaining work

- **Generator-given vs learned.** The A5-vs-H9 overlap is generator-given
  by design (deep-overlap hard negative). What was LEARNABLE but
  unexpressed was the own-device familiarity surface; Wave-24 adds it
  without touching generator constants (no 3.0×-amount, web-channel,
  or minute-260 features). v6's A2/A3 attack-set gains carry over from
  the Wave-21 features; its A5 recovery over v5 comes from idx 31–32.
- **The gate did its job, twice.** v5 failed on A5 (real regression,
  correctly blocked). v6 fixed A5 but failed the AUC bar (+0.0033);
  under the same-window policy that is a NO, and v4 stays champion.
- **Irreducible per-transaction surface.** A5-ring vs H9 is separable
  only via cross-member device sharing (graph context). The GNN tower
  carries it on the gate window (v6 gate-window A5 recall 0.9333 with
  real embeddings vs 0.6944 cold-start) but NOT in cold-start serving —
  the same documented serving gap as A4 device_reuse (v6 evasion 1.0,
  recall 0.533). Closing it means serving nightly member embeddings at
  /score time, an infra item, not a model item.
- **A3 geo_mask evasion** stays high (0.853, improved from 1.0 via
  timing-jitter resistance): masking converts A3 into exactly H7
  (legit travel) — unchanged from the Wave-21 finding.
- **H9 false-positive cost** is now visible and priced in: v4's
  champion A5 performance costs an 83.8% FP rate on the H9 pattern;
  any future challenger that buys A5 recall the same way should be
  interrogated with the `h9_hard_negative` block in
  `ml/models/adversarial_report.json`, not recall alone.
- Threshold policy and cost anchors unchanged (v6: mcmc 0.2244 binding,
  cost threshold 0.0367 non-binding — same shape as v4/v5).

## 6. Wave 26 — serving graph-context gap CLOSED; gate re-run honestly, v6 still fails on A5

Wave 26 ML-track work item: close the "A5-ring vs H9 remains
per-transaction irreducible without serving GNN embeddings at /score
time" infra gap (§5), then re-run the full promotion gate with graph
context LIVE. **Outcome: the gap is closed in serve.py and the
adversarial harness, but the measured effect of live embeddings is
SMALL on a disjoint window (v6 A5 recall 0.6944 -> 0.7500), and v6
FAILS the archetype Wilson-LB guard on A5 (delta -0.2426 < -0.10)
despite PASSING the AUC gate (+0.0114 >= +0.005). v4 remains champion;
v6 remains challenger.** All numbers reproducible from
`ml/models/graph_context_eval.json` (`python3 -m pfa_ml.graph_eval`).

### What shipped (serving change)

- `pfa_ml/graph_index.py` (new): a tenant-scoped serving-time
  device<->member index plus live GNN embedding computation. It is
  built from the SAME data source the features come from — synthetic
  mode: the same window (`members.jsonl` / `transactions.jsonl`); PG
  mode: the lakehouse parquet from `pfa_ml.extract` (contribution /
  rsa_account tables). **Documented PG caveat:** the current production
  contribution extract carries NO `device_id` (contributions arrive via
  employer remittance files — `extract.EXTRACTION_SQL`), so PG-mode
  graph context starts member-only and device edges accrue from /score
  traffic itself until device capture lands. Node/edge construction is
  shared with training via `FraudGraph.from_records` (refactored out of
  `FraudGraph.build`) so train/serve cannot drift.
- `serve.py`: loads the champion version's OWN `gnn.pt` alongside
  `fraudfusion.pt` (GraphSAGE is inductive — the trained weights embed
  the live graph; no serve-time training, no transductive label leak).
  `/score` resolves the GNN tower input in priority order: explicit
  `gnn_embedding` body override > live index lookup > honest zeros.
  Every scored txn and its history are observed into the index AFTER
  the lookup, so a first-seen member keeps the genuine cold zero on
  that request while their device edges link up for subsequent scores.
  The response carries `"gnn": "override" | "live" | "cold" |
  "unavailable"` — cold-start honesty is now explicit in the API.
  `ML_GRAPH_DATA_DIR` seeds the index at startup; `ML_GRAPH_TENANT`
  scopes it (no cross-tenant leak — node keys are tenant-namespaced).
- `adversarial.py`: `score_sample` / `evasion_suite` /
  `per_archetype_recall` accept a live `embeddings` map;
  `run_evasion_report` now defaults to live-graph scoring when the
  evaluated version carries a GNN artifact (matching production) and
  records the scoring mode in the report.
- `pfa_ml/graph_eval.py` (new): the Wave-26 re-evaluation harness —
  scores champion (native feature prefix) and challenger with live
  embeddings from their own registered `gnn.pt` over the serving index
  built from the attack window (nightly-snapshot semantics, matching
  training-time graph construction), then runs the full promotion gate
  with continuous.py semantics. Never writes the registry.
- Tests: `tests/test_graph_index.py` (9 tests — ring device found,
  cold-start zero then live, ring neighbourhood, no cross-tenant leak,
  observe idempotency/cache invalidation, jsonl+parquet loading, /score
  live-vs-cold-vs-override end to end). Suite: 109 tests, all green.

### Measured effect (attack set: seed 4242, 800 members, 10 months)

Cold vs live, full-set surface (from `graph_context_eval.json`):

| model | A5 recall cold | A5 recall live | A5-ring recall cold | A5-ring recall live | H9 FP cold | H9 FP live |
|---|---|---|---|---|---|---|
| v4 champion (27-dim prefix) | 0.9167 | 0.9167 | 0.9545 | 0.9545 | 0.8378 | 0.8378 |
| v6 challenger (33-dim) | 0.6944 | **0.7500** | 0.5455 | **0.5909** | 0.5068 | 0.5338 |

Gate on the same validation window (last 20% of days), live embeddings:

- AUC: v6 0.9806 vs v4 0.9692 -> gain **+0.0114 >= +0.005: PASS**.
- Archetype Wilson-LB guard: A1 +0.0479, A2 +0.4634, A3 +0.4945,
  A4 0.0 — all inside the band — but **A5 -0.2426 < -0.10: FAIL**
  (v6 LB 0.5907 vs v4 LB 0.8333). Decision: **NO promotion**; v4 stays
  champion, v6 stays challenger. The gate did its job a third time:
  the challenger wins AUC overall while remaining materially weaker on
  A5's Wilson lower bound, and the guard reads that as a regression.

### Why live embeddings help less than the gate-window numbers suggested

The §5 figure (v6 gate-window A5 recall 0.9333 "with real embeddings")
came from out-of-fold embeddings TRAINED on that same window — the GNN
had fitted that exact graph's structure. Wave-26 measures the
production-faithful path instead: the REGISTERED `gnn.pt` applied
inductively to a fresh, disjoint graph. Transfer is real but modest
(v6 A5 +0.056, A5-ring +0.045), and even window-trained out-of-fold
embeddings on the attack graph land at the same level (A5 0.7222,
A5-ring 0.5455) — the ring-device signal in a fresh graph is simply
weak next to the tabular/sequence towers, and v4's apparent A5
dominance remains bought by flagging 84% of H9 (unchanged by graph
context: 0.8378 both ways). In production, where the nightly graph
CONTAINS the served members' own long histories (not a disjoint
population), transfer should sit between these two measurements; the
honest statement is that the infra gap is closed and the residual
A5-ring surface is now a MODEL problem, not a serving one.

### Remaining work

- ~~PG device capture~~ **LANDED (Wave 26 follow-up, migration
  0042_device_capture.sql).** The employer-remittance contribution
  stream honestly still carries no device context — but the
  MEMBER-FACING money paths now capture the OPTIONAL opaque client
  device id: instant rail top-ups (`instant_topup.device_id`),
  micropension contingent withdrawals (`micropension_withdrawal.device_id`),
  and the `member_device` first-seen registry (first_seen is the
  device-tenure anchor, monotonic LEAST at the DB level). Capture is
  FAIL-OPEN by contract: the client supplies `X-Device-ID` (preferred)
  or the `device_id` body field; a missing id is never an error and
  never creates a row (pre-Wave-26 rows stay NULL — the encoder's
  "unknown" bucket). PRIVACY STANCE (NDPA): the id is an opaque
  client-generated token — never derived from hardware ids/IMEI/phone
  or any other PII; only the capture FACT (`device_captured: bool`)
  lands in the audit chain, never the raw id. Autopay debits are
  server-side scheduled runs (no client request exists at debit time),
  so the member-device edge is recorded at plan registration instead of
  on `autopay_run`. The lakehouse extract
  (`pfa_ml.extract.EXTRACTION_SQL`) now UNIONs the member-facing
  streams into `transactions.parquet` with `device_id` (NULL on the
  remittance stream), so `graph_index.from_data_dir` builds real
  member<->device edges from PG data when present; older parquets
  without the column still load member-only (backfill-compat, tested in
  `ml/tests/test_extract.py` + `test_graph_index.py`). One honest ID
  caveat: `instant_topup.member_id` is the person id while the members
  parquet keys on `rsa_account.id` — edges form where the ids align.
- Nightly re-embedding job: the serving index supports it
  (`embeddings()` is cached and invalidated on change); wiring a
  scheduled snapshot+embed publication is the ops follow-up.
- If a future challenger is to beat v4 on A5 honestly, it must raise
  A5's Wilson LB WITHOUT v4's H9 false-positive strategy — the
  `h9_fp_rate` surface in `graph_context_eval.json` is the check.
- Nightly re-embedding job: the serving index supports it
  (`embeddings()` is cached and invalidated on change); wiring a
  scheduled snapshot+embed publication is the ops follow-up.
- If a future challenger is to beat v4 on A5 honestly, it must raise
  A5's Wilson LB WITHOUT v4's H9 false-positive strategy — the
  `h9_fp_rate` surface in `graph_context_eval.json` is the check.

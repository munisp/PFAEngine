"""Training pipeline: GNN -> member embeddings -> FraudFusion -> MCMC
threshold calibration -> versioned artifact + registry entry.

Real training loops (Adam, BCE, early stopping on validation AUC).
Chronological split (last 20% of days = validation) to mimic production
forward deployment — no random leakage.

Artifacts per run (registry-managed):
  fraudfusion.pt   — FraudFusion weights (torch.save state_dict)
  gnn.pt           — GraphSAGEFraud weights
  meta.json        — feature version, dataset hash, metrics, threshold
"""
from __future__ import annotations

import argparse
import json
import math
import tempfile
import time
from collections import defaultdict
from pathlib import Path

import numpy as np
import torch
from torch import nn

from pfa_ml.features import batch_encode, feature_version_hash
from pfa_ml.graph import FraudGraph
from pfa_ml.models.fraud_fusion import FraudFusion
from pfa_ml.models.gnn import (DEFAULT_ARCH, GraphSAGEFraud, make_gnn)
from pfa_ml.models.mcmc import ThresholdMCMC
from pfa_ml.registry import Registry
from pfa_ml.threshold_policy import recommend_threshold


def load_samples(data_dir: Path):
    members = {json.loads(l)["member_id"]: json.loads(l)
               for l in open(data_dir / "members.jsonl")}
    txns = [json.loads(l) for l in open(data_dir / "transactions.jsonl")]
    by_member: dict[str, list[dict]] = defaultdict(list)
    samples = []
    for t in txns:
        hist = by_member[t["member_id"]]
        samples.append((t, list(hist)))
        hist.append(t)
    return members, txns, samples


def auc(scores: np.ndarray, labels: np.ndarray) -> float:
    order = np.argsort(scores)
    ranks = np.empty_like(order, dtype=np.float64)
    ranks[order] = np.arange(1, len(scores) + 1)
    pos = labels == 1
    n_pos, n_neg = pos.sum(), (~pos).sum()
    if n_pos == 0 or n_neg == 0:
        return 0.5
    return float((ranks[pos].sum() - n_pos * (n_pos + 1) / 2) / (n_pos * n_neg))


def train_gnn(g: FraudGraph, epochs: int, lr: float = 5e-3,
              exclude: torch.Tensor | None = None,
              verbose: bool = False,
              arch: str = DEFAULT_ARCH) -> tuple[GraphSAGEFraud, float]:
    """Train the GNN tower (`arch` selects the architecture — Wave 28,
    pfa_ml.models.gnn.make_gnn; the graph's feat_mode must match the
    architecture's expected node-feature width). `exclude` (bool mask
    over member nodes) removes members from BOTH training and its own
    validation — used for k-fold out-of-fold embedding generation
    (prevents transductive label leak into the fusion tower)."""
    x = torch.as_tensor(g.node_feat)
    ei = torch.as_tensor(g.edge_index())
    mi = torch.arange(len(g.member_idx))
    y = torch.as_tensor(g.member_labels, dtype=torch.float32)
    if exclude is not None:
        keep = ~exclude
        pool = mi[keep]
    else:
        pool = mi
    n_val = max(1, len(pool) // 5)
    val_idx, tr_idx = pool[:n_val], pool[n_val:]
    model = make_gnn(arch)
    assert model.in_dim == x.shape[1], (
        f"arch {arch!r} expects {model.in_dim}-dim node features "
        f"({model.feat_mode} mode) but the graph carries {x.shape[1]} — "
        "build the FraudGraph with the tower's feat_mode")
    opt = torch.optim.Adam(model.parameters(), lr=lr)
    lossf = nn.BCELoss(reduction="none")
    best_auc, best_state = 0.0, None
    for ep in range(epochs):
        model.train()
        opt.zero_grad()
        p = model(x, ei, tr_idx)
        pos_w = torch.where(y[tr_idx] == 1, 20.0, 1.0)
        loss = (lossf(p, y[tr_idx]) * pos_w).sum() / pos_w.sum()
        loss.backward()
        opt.step()
        model.eval()
        with torch.no_grad():
            pv = model(x, ei, val_idx).numpy()
        a = auc(pv, y[val_idx].numpy())
        if a >= best_auc:
            best_auc, best_state = a, {k: v.clone() for k, v in
                                       model.state_dict().items()}
        if verbose and ep % 5 == 0:
            print(f"  gnn epoch {ep}: loss={loss.item():.4f} val_auc={a:.4f}")
    if best_state:
        model.load_state_dict(best_state)
    return model, best_auc


def val_cut(days) -> int:
    """Chronological split point shared by the fusion split and the
    graph window split: last 20% of days is the validation window."""
    return int(max(days) * 0.8)


def train_fusion(samples, member_emb: dict[str, np.ndarray],
                 epochs: int, lr: float = 5e-3, verbose: bool = False,
                 val_emb: dict[str, np.ndarray] | None = None):
    max_day = max(t["day"] for t, _ in samples)
    cut = int(max_day * 0.8)
    train = [(t, h) for t, h in samples if t["day"] < cut]
    val = [(t, h) for t, h in samples if t["day"] >= cut]
    Xtab, Xseq, y = batch_encode(train)
    Vtab, Vseq, vy = batch_encode(val)

    def emb_of(sampleset, emb_map):
        return np.stack([emb_map.get(t["member_id"],
                                     np.zeros(32, np.float32))
                         for t, _ in sampleset]).astype(np.float32)

    # Wave 27: `val_emb` carries the SERVE-CONSISTENT embeddings for the
    # validation window (registered-GNN-trained-on-train-window applied
    # inductively), while `member_emb` carries the leak-free out-of-fold
    # embeddings for the training rows — see run_training.
    Xemb = emb_of(train, member_emb)
    Vemb = emb_of(val, val_emb if val_emb is not None else member_emb)
    model = FraudFusion()
    opt = torch.optim.Adam(model.parameters(), lr=lr)
    lossf = nn.BCELoss(reduction="none")
    yt = torch.as_tensor(y, dtype=torch.float32)
    pos_w = torch.where(yt == 1, 20.0, 1.0)
    Xt = torch.as_tensor(Xtab); Xs = torch.as_tensor(Xseq)
    Xe = torch.as_tensor(Xemb)
    best_auc, best_state = 0.0, None
    bs = 512
    for ep in range(epochs):
        model.train()
        perm = torch.randperm(len(Xt))
        tot = 0.0
        for i in range(0, len(Xt), bs):
            idx = perm[i:i + bs]
            opt.zero_grad()
            p = model(Xt[idx], Xs[idx], Xe[idx])
            loss = (lossf(p, yt[idx]) * pos_w[idx]).sum() / pos_w[idx].sum()
            loss.backward()
            opt.step()
            tot += loss.item()
        model.eval()
        with torch.no_grad():
            pv = model(torch.as_tensor(Vtab), torch.as_tensor(Vseq),
                       torch.as_tensor(Vemb)).numpy()
        a = auc(pv, vy)
        if a >= best_auc:
            best_auc, best_state = a, {k: v.clone() for k, v in
                                       model.state_dict().items()}
        if verbose and ep % 2 == 0:
            print(f"  fusion epoch {ep}: loss={tot:.3f} val_auc={a:.4f}")
    if best_state:
        model.load_state_dict(best_state)
    # per-row archetype labels for the validation window ("" for
    # non-fraud rows) — aligned with the arrays from batch_encode(val);
    # per-row member ids so the promotion gate can re-embed the window
    # with the CHAMPION's own tower (Wave 28, heterogeneous towers).
    val_arch = [t.get("archetype") or "" for t, _ in val]
    val_mids = [t["member_id"] for t, _ in val]
    return model, best_auc, pv, vy, (Vtab, Vseq, Vemb), val_arch, val_mids


def out_of_fold_embeddings(g: FraudGraph, epochs: int, folds: int = 5,
                           verbose: bool = False,
                           embed_graph: FraudGraph | None = None,
                           arch: str = DEFAULT_ARCH
                           ) -> dict[str, np.ndarray]:
    """K-fold transductive-leakage control: for each fold, train a GNN with
    that fold's members EXCLUDED, then embed them. Fusion therefore trains
    on embeddings produced by models that never saw those members' labels —
    matching production, where embeddings are computed nightly and never
    encode the scored member's own future label.

    `embed_graph` (Wave 27) applies each fold model INDUCTIVELY to a
    different (larger) graph — e.g. trained on the train-window graph,
    embedded on the full-window graph — exactly how the registered gnn.pt
    is applied to the live serving graph (pfa_ml.graph_index). Defaults
    to `g` (pre-Wave-27 transductive behaviour)."""
    n = len(g.member_idx)
    eg = embed_graph or g
    emb = np.zeros((n, 32), dtype=np.float32)
    fold_id = np.arange(n) % folds
    x = torch.as_tensor(eg.node_feat)
    ei = torch.as_tensor(eg.edge_index())
    for f in range(folds):
        excl = torch.zeros(n, dtype=torch.bool)
        excl[fold_id == f] = True
        model, _ = train_gnn(g, epochs=epochs, exclude=excl, arch=arch)
        model.eval()
        with torch.no_grad():
            e = model.embed(x, ei).numpy()
        # members occupy nodes 0..n-1 in BOTH graphs (same member order)
        emb[fold_id == f] = e[:n][fold_id == f]
        if verbose:
            print(f"  fold {f}: embedded {(fold_id == f).sum()} members")
    return {mid: emb[i] for mid, i in g.member_idx.items()}


def inductive_embeddings(gnn: GraphSAGEFraud, g: FraudGraph
                         ) -> dict[str, np.ndarray]:
    """member_id -> embedding from applying a trained GNN inductively to
    graph `g` — the same computation the serving graph index performs
    (pfa_ml.graph_index.GraphContextIndex.embeddings)."""
    gnn.eval()
    with torch.no_grad():
        e = gnn.embed(torch.as_tensor(g.node_feat),
                      torch.as_tensor(g.edge_index())).numpy()
    return {mid: e[i].astype(np.float32, copy=False)
            for mid, i in g.member_idx.items()}


def wilson_interval(k: int, n: int, z: float = 1.96
                    ) -> tuple[float, float]:
    """Wilson score interval for a binomial proportion — the honest CI
    for small-n per-archetype recall (unlike the normal approximation it
    respects [0, 1] and behaves at k=0 / k=n). n=0 is uninformative."""
    if n <= 0:
        return (0.0, 1.0)
    p = k / n
    denom = 1.0 + z * z / n
    centre = (p + z * z / (2 * n)) / denom
    half = z * math.sqrt(p * (1 - p) / n + z * z / (4 * n * n)) / denom
    return (max(0.0, centre - half), min(1.0, centre + half))


def archetype_stats(probs, labels, archetypes, threshold: float) -> dict:
    """Recall at `threshold` per fraud archetype with Wilson 95% CIs.

    probs/labels/archetypes are aligned arrays over a scored window;
    only labelled-fraud rows carry an archetype ("" otherwise). Small
    supports are reported honestly: recall is a point estimate, the
    Wilson interval carries the uncertainty (Wave 17's A1 support=2
    recall 0.0 vs 1.0 was statistically meaningless without it)."""
    probs = np.asarray(probs, dtype=np.float64)
    labels = np.asarray(labels).astype(int)
    counts: dict[str, list[int]] = {}
    for p, y, a in zip(probs, labels, archetypes):
        if y != 1 or not a:
            continue
        st = counts.setdefault(a, [0, 0])
        st[1] += 1
        st[0] += int(p >= threshold)
    out = {}
    for a, (hits, n) in sorted(counts.items()):
        lo, hi = wilson_interval(hits, n)
        out[a] = {"support": n, "recall": round(hits / n, 4),
                  "wilson95": [round(lo, 4), round(hi, 4)]}
    return out


def run_training(data_dir: str | Path, epochs: int = 8, verbose: bool = True,
                 registry: Registry | None = None,
                 threshold_floor: float | None = None) -> dict:
    data_dir = Path(data_dir)
    reg = registry or Registry()
    t0 = time.time()
    manifest = json.loads((data_dir / "manifest.json").read_text())
    if verbose:
        print(f"[train] dataset {manifest['dataset_sha256'][:12]} "
              f"txns={manifest['transactions']} fraud={manifest['fraud_txns']}")

    # Wave 27 graph-context-aware training (docs/ML-V7.md): the GNN
    # tower is trained the way serving uses it. Supervision comes from
    # the TRAIN window only (labels after the chronological cut never
    # reach GNN training), and embeddings are produced by INDUCTIVE
    # application to the full-window graph — the same computation the
    # serving graph index performs with the registered gnn.pt
    # (pfa_ml.graph_index). Pre-Wave-27 the tower was trained on the
    # full-window graph and the fusion trained on transductive
    # out-of-fold embeddings of that same graph — a train/serve skew
    # against the production /score path. Out-of-fold exclusion is
    # kept for the training rows (a fold model never sees its own
    # members' labels); validation rows use the registered-style
    # full model applied inductively, which is leak-free for the
    # val window by construction (val-window labels are not in the
    # train-window graph's supervision at all).
    members, txns, samples = load_samples(data_dir)
    cut = val_cut(t["day"] for t in txns)
    member_records = list(members.values())
    # Wave 28: the GNN tower's architecture (pfa_ml.models.gnn) fixes
    # the node-feature layout; graphs for BOTH windows are built in the
    # tower's feat_mode so train/serve never drift (serving derives the
    # same mode from the registered gnn.pt — pfa_ml.graph_index).
    gnn_arch = DEFAULT_ARCH
    feat_mode = make_gnn(gnn_arch).feat_mode
    g_full = FraudGraph.from_records(member_records, txns,
                                     feat_mode=feat_mode)
    g_train = FraudGraph.from_records(
        member_records, [t for t in txns if t["day"] < cut],
        feat_mode=feat_mode)
    gnn, gnn_auc = train_gnn(g_train, epochs=epochs, verbose=verbose,
                             arch=gnn_arch)
    member_emb = out_of_fold_embeddings(g_train, epochs=max(3, epochs // 2),
                                        verbose=verbose, embed_graph=g_full,
                                        arch=gnn_arch)
    val_emb = inductive_embeddings(gnn, g_full)

    fusion, fusion_auc, val_probs, val_labels, val_arrays, val_arch, \
        val_mids = train_fusion(samples, member_emb, epochs=epochs,
                                verbose=verbose, val_emb=val_emb)

    mcmc = ThresholdMCMC()
    cal = mcmc.sample(val_probs, val_labels)

    # Wave 19 threshold policy: explicit cost model (analyst review cost
    # vs expected fraud loss) solved on the validation window, combined
    # with the MCMC calibration as max(mcmc, cost) — see
    # pfa_ml/threshold_policy.py. `threshold_floor` is the ops override
    # (ML_THRESHOLD_FLOOR) threaded through by continuous.py.
    policy = recommend_threshold(val_probs, val_labels,
                                 cal["threshold_mean"],
                                 floor=threshold_floor)
    thr = policy["chosen_threshold"]
    pred = val_probs >= thr
    tp = int((pred & (val_labels == 1)).sum())
    fn = int(((~pred) & (val_labels == 1)).sum())
    fp = int((pred & (val_labels == 0)).sum())
    precision = tp / max(tp + fp, 1)
    recall = tp / max(tp + fn, 1)

    # per-archetype recall at the CHOSEN threshold with Wilson CIs,
    # computed on the same validation arrays the gate uses
    arch_recall = archetype_stats(val_probs, val_labels, val_arch, thr)
    arch_vals = [v["recall"] for v in arch_recall.values()]

    metrics = {"gnn_val_auc": round(gnn_auc, 4),
               "fusion_val_auc": round(fusion_auc, 4),
               "mcmc_threshold": round(cal["threshold_mean"], 4),
               "cost_threshold": round(policy["cost_threshold"], 4),
               "chosen_threshold": round(thr, 4),
               "threshold_policy": policy["policy"],
               "precision": round(precision, 4),
               "recall": round(recall, 4),
               "per_archetype_recall": arch_recall,
               "min_archetype_recall": (round(min(arch_vals), 4)
                                        if arch_vals else None),
               "train_seconds": round(time.time() - t0, 1),
               # Wave 27: GNN tower trained on the train window only and
               # applied inductively (serve-consistent, leak-free) —
               # see docs/ML-V7.md.
               "gnn_embedding_mode": "train-window-inductive",
               # Wave 28: GNN tower architecture + node-feature mode
               # (docs/ML-V8.md) — the registry record pins exactly
               # which representation tower produced this artifact.
               "gnn_arch": gnn_arch,
               "gnn_feat_mode": feat_mode}
    with tempfile.TemporaryDirectory() as tmp:
        tmp = Path(tmp)
        torch.save(fusion.state_dict(), tmp / "fraudfusion.pt")
        torch.save(gnn.state_dict(), tmp / "gnn.pt")
        (tmp / "meta.json").write_text(json.dumps({
            "feature_version": feature_version_hash(),
            "dataset_sha256": manifest["dataset_sha256"],
            # serving reads `threshold` — the CHOSEN operating point
            "threshold": thr,
            "threshold_ci": [cal["threshold_p05"], cal["threshold_p95"]],
            "mcmc_threshold": cal["threshold_mean"],
            "cost_threshold": policy["cost_threshold"],
            "cost_threshold_ci95": policy["cost_threshold_ci95"],
            "threshold_floor": policy["floor"],
            "threshold_policy": policy["policy"],
            "cost_model": policy["cost_model"],
            "expected_cost_per_10k": policy["expected_cost_per_10k"],
            "metrics": metrics,
        }, indent=2))
        version = reg.register("fraudfusion", tmp, metrics,
                               meta={"data_source": manifest.get("source",
                                                                 "synthetic"),
                                     "dataset": manifest["dataset_sha256"]})
    if verbose:
        print(f"[train] registered fraudfusion v{version}: {metrics}")
    # `val` carries the in-process validation arrays (never serialised):
    # continuous.py scores the incumbent champion on the SAME window so
    # the promotion gate compares like with like.
    Vtab, Vseq, Vemb = val_arrays
    return {"version": version, "metrics": metrics, "threshold": cal,
            "threshold_policy": policy,
            "val": {"tab": Vtab, "seq": Vseq, "emb": Vemb,
                    "members": val_mids,
                    "y": val_labels, "archetypes": val_arch}}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", default="/tmp/pfa-data")
    ap.add_argument("--epochs", type=int, default=8)
    args = ap.parse_args()
    run_training(args.data, epochs=args.epochs)


if __name__ == "__main__":
    main()

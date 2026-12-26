"""Wave-28 GNN-representation ablation (docs/ML-V8.md).

Measures, on the Wave-21/27 attack set (seed 4242, 800 members, 10
months — the SAME protocol docs/ML-V7.md §1 used), whether each
candidate tower carries the A5-ring device-sharing signal inductively:

  * the GNN is trained on the TRAIN-window graph only (last 20% of
    days held out — the production run_training window contract),
  * then applied INDUCTIVELY to the full-window graph (exactly how
    serve.py / graph_eval apply the registered gnn.pt),
  * and the A5-vs-H9 band AUC is measured two ways:
      - head AUC: the tower's own member_head probabilities
        (Wave-27-comparable measurement),
      - embedding AUC: 5-fold CV logistic regression over the member
        embeddings on the band (representation quality, no head
        confound).

Bands: A5-ring (A5 episodes on dev-ring-* devices — the irreducible
surface), A5-own (A5 on the victim's own device), A5-all, vs H9 hard
negatives. Controls: the raw structural signals (member max-device-
sharing = struct idx 9, and the Wave-27 device member-count) measured
directly, so the table shows representation vs raw signal honestly.

CLI: python3 -m pfa_ml.repr_ablation [--seed 4242 --members 800
     --months 10 --epochs 8 --out ml/models/gnn_repr_ablation.json]
"""
from __future__ import annotations

import argparse
import json
import tempfile
import time
from pathlib import Path

import numpy as np
import torch

from pfa_ml import synthgen
from pfa_ml.graph import FraudGraph
from pfa_ml.models.gnn import make_gnn
from pfa_ml.train import auc, inductive_embeddings, load_samples, \
    train_gnn, val_cut

ARCHES = [
    "sage",                 # legacy mean tower — Wave-27 control
    "sage_mps",             # (a) multi-pooling mean+max+sum
    "sage_attn",            # (b) attention-weighted aggregation
    "sage_struct",          # (c) structural node features, mean tower
    "sage_mps_struct",      # (a)+(c)
    "sage_attn_struct",     # (b)+(c)
    "sage_struct_jk",       # (c)+(d)
    "sage_mps_struct_jk",   # (a)+(c)+(d)
    "sage_attn_struct_jk",  # (b)+(c)+(d)
]


def _band_labels(samples):
    """member_id -> band name for the A5/H9 surface."""
    band: dict[str, str] = {}
    for t, _ in samples:
        mid = t["member_id"]
        if t.get("archetype") == "A5":
            ring = t.get("device_id", "").startswith("dev-ring-")
            prev = band.get(mid)
            if prev != "a5_ring":  # ring wins over own
                band[mid] = "a5_ring" if ring else "a5_own"
        elif t.get("hn_kind") == "H9":
            band.setdefault(mid, "h9")
    return band


def _logreg_cv_auc(X: np.ndarray, y: np.ndarray, folds: int = 5,
                   seed: int = 0) -> float:
    """5-fold CV logistic-regression AUC (sklearn) — how well the
    REPRESENTATION itself separates the band, no tower-head confound."""
    from sklearn.linear_model import LogisticRegression
    from sklearn.model_selection import StratifiedKFold
    counts = np.bincount(np.asarray(y, dtype=int))
    folds = int(min(folds, counts.min())) if len(counts) > 1 else 0
    if folds < 2:
        return 0.5  # band support too small to cross-validate honestly
    skf = StratifiedKFold(n_splits=folds, shuffle=True,
                          random_state=seed)
    prob = np.zeros(len(y))
    for tr, te in skf.split(X, y):
        clf = LogisticRegression(max_iter=1000)
        clf.fit(X[tr], y[tr])
        prob[te] = clf.predict_proba(X[te])[:, 1]
    return auc(prob, y)


def _band_aucs(scores: dict[str, float], band: dict[str, str],
               pos: str) -> float | None:
    ids = [m for m, b in band.items() if b in (pos, "h9")]
    y = np.array([1 if band[m] == pos else 0 for m in ids])
    s = np.array([scores[m] for m in ids])
    if y.sum() == 0 or (~y.astype(bool)).sum() == 0:
        return None
    return round(auc(s, y), 4)


def _emb_band_aucs(emb: dict[str, np.ndarray], band: dict[str, str],
                   pos: str) -> float | None:
    ids = [m for m, b in band.items() if b in (pos, "h9")]
    y = np.array([1 if band[m] == pos else 0 for m in ids])
    if y.sum() == 0 or (~y.astype(bool)).sum() == 0:
        return None
    X = np.stack([emb[m] for m in ids])
    return round(_logreg_cv_auc(X, y), 4)


def evaluate_arch(arch: str, members, txns, samples, cut: int,
                  epochs: int, seed: int = 4242) -> dict:
    """Train one candidate tower on the train window, embed the full
    window inductively, and measure the band AUCs."""
    torch.manual_seed(seed)
    np.random.seed(seed)
    tower = make_gnn(arch)
    mode = tower.feat_mode
    recs = list(members.values())
    g_train = FraudGraph.from_records(
        recs, [t for t in txns if t["day"] < cut], feat_mode=mode)
    g_full = FraudGraph.from_records(recs, txns, feat_mode=mode)
    model, gnn_auc = train_gnn(g_train, epochs=epochs, arch=arch)
    emb = inductive_embeddings(model, g_full)
    band = _band_labels(samples)
    # member_head probabilities on the full graph (inductive)
    x = torch.as_tensor(g_full.node_feat)
    ei = torch.as_tensor(g_full.edge_index())
    model.eval()
    with torch.no_grad():
        probs = model(x, ei, torch.arange(len(g_full.member_idx))).numpy()
    head = {mid: float(probs[i]) for mid, i in g_full.member_idx.items()}
    out = {"arch": arch, "pooling": getattr(model, "pooling", "mean"),
           "feat_mode": mode, "jk": bool(getattr(model, "jk", False)),
           "gnn_val_auc_train_window": round(gnn_auc, 4),
           "head_band_auc": {}, "emb_band_auc": {}}
    for pos in ("a5_ring", "a5_own", "a5_all"):
        p = "a5_ring" if pos == "a5_all" else pos
        if pos == "a5_all":
            ids = [m for m, b in band.items() if b.startswith("a5")]
            y = np.array([1 if band[m].startswith("a5") else 0
                          for m, b in band.items()
                          if b.startswith("a5") or b == "h9"])
            ids2 = [m for m, b in band.items()
                    if b.startswith("a5") or b == "h9"]
            s = np.array([head[m] for m in ids2])
            out["head_band_auc"][pos] = round(auc(s, y), 4)
            X = np.stack([emb[m] for m in ids2])
            out["emb_band_auc"][pos] = round(_logreg_cv_auc(X, y), 4)
        else:
            out["head_band_auc"][pos] = _band_aucs(head, band, p)
            out["emb_band_auc"][pos] = _emb_band_aucs(emb, band, p)
    return out


def run_ablation(members_n: int = 800, months: int = 10, seed: int = 4242,
                 epochs: int = 8, arches: list[str] | None = None,
                 init_seeds: tuple[int, ...] = (4242, 7, 99),
                 out: str | Path | None = None) -> dict:
    """`seed` fixes the DATASET (the protocol attack set — never swept);
    `init_seeds` averages tower initialisation noise across repetitions
    so the ranking is not a single-draw artifact (band support is
    small: ~11 ring members)."""
    t0 = time.time()
    gen = synthgen.Generator(seed=seed, n_members=members_n,
                             n_months=months)
    report: dict = {"generated_at": int(time.time()),
                    "dataset": {"members": members_n, "months": months,
                                "seed": seed},
                    "protocol": "train-window GNN, inductive full-window "
                                "embeddings (docs/ML-V7.md contract), "
                                "band = A5-ring/A5-own/A5-all vs H9"}
    with tempfile.TemporaryDirectory() as tmp:
        gen.run(Path(tmp))
        members, txns, samples = load_samples(Path(tmp))
        cut = val_cut(t["day"] for t in txns)
        band = _band_labels(samples)
        report["band_support"] = {
            b: sum(1 for v in band.values() if v == b)
            for b in ("a5_ring", "a5_own", "h9")}
        # ---- raw structural controls --------------------------------
        g_struct = FraudGraph.from_records(
            list(members.values()), txns, feat_mode="struct")
        share = {m: float(g_struct.node_feat[i, 9])
                 for m, i in g_struct.member_idx.items()}
        report["controls"] = {
            "raw_member_max_sharing_idx9": {
                pos: _band_aucs(share, band, pos)
                for pos in ("a5_ring", "a5_own")},
        }
        results = []
        for arch in (arches or ARCHES):
            print(f"[ablation] {arch} ...", flush=True)
            runs = [evaluate_arch(arch, members, txns, samples,
                                  cut, epochs, seed=s)
                    for s in init_seeds]
            agg = {"arch": arch, "pooling": runs[0]["pooling"],
                   "feat_mode": runs[0]["feat_mode"],
                   "jk": runs[0]["jk"], "init_seeds": list(init_seeds),
                   "gnn_val_auc_train_window": round(float(np.mean(
                       [r["gnn_val_auc_train_window"] for r in runs])), 4),
                   "head_band_auc": {}, "emb_band_auc": {},
                   "per_seed": runs}
            for metric in ("head_band_auc", "emb_band_auc"):
                for pos in ("a5_ring", "a5_own", "a5_all"):
                    vals = [r[metric][pos] for r in runs
                            if r[metric].get(pos) is not None]
                    agg[metric][pos] = (round(float(np.mean(vals)), 4)
                                        if vals else None)
            results.append(agg)
        report["candidates"] = results
    report["seconds"] = round(time.time() - t0, 1)
    if out:
        p = Path(out)
        tmp_p = p.with_name(p.name + ".tmp")
        tmp_p.write_text(json.dumps(report, indent=2))
        tmp_p.replace(p)
    return report


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--members", type=int, default=800)
    ap.add_argument("--months", type=int, default=10)
    ap.add_argument("--seed", type=int, default=4242)
    ap.add_argument("--epochs", type=int, default=8)
    ap.add_argument("--out", default=None)
    args = ap.parse_args()
    rep = run_ablation(members_n=args.members, months=args.months,
                       seed=args.seed, epochs=args.epochs, out=args.out)
    print(json.dumps({"band_support": rep.get("band_support"),
                      "controls": rep.get("controls"),
                      "candidates": rep.get("candidates"),
                      "seconds": rep.get("seconds")}, indent=2))


if __name__ == "__main__":
    main()

"""Wave-26 gate re-evaluation with LIVE serving graph context.

Closes the A5-ring infra gap documented in docs/ML-A5-H9.md §5: the
cold-start serving path zeroed the GNN tower. This harness scores the
attack set (default: seed 4242, 800 members, 10 months — the same
adversarial suite window) the way the production /score path now does:

  * the serving graph index (pfa_ml.graph_index) is built from the SAME
    window the features come from (nightly-snapshot semantics: the graph
    contains every txn in the window, matching training-time graph
    construction — strictly-causal intra-window snapshots are the
    production refinement),
  * each candidate is scored with the LIVE member embedding from its OWN
    registered GNN artifact (models/fraudfusion/vN/gnn.pt), the champion
    on its native feature PREFIX (append-only contract),

and re-runs the full promotion gate (continuous.py semantics): AUC gain
>= min_gain on the same validation window (last 20% of days) AND no
archetype Wilson-LB regression > 0.10. The decision is reported; when
both gates pass the caller promotes (this module never writes the
registry — promotion goes through Registry.promote so the audit trail
stays uniform).

Also reports the A5-ring / H9 surface the graph context was built for:
A5 recall overall and on ring-device txns, and the H9 hard-negative
false-positive rate, cold vs live, per candidate.

CLI: python3 -m pfa_ml.graph_eval [--members 800 --months 10
     --seed 4242 --out ml/models/graph_context_eval.json]
"""
from __future__ import annotations

import argparse
import json
import tempfile
import time
from pathlib import Path

import numpy as np

from pfa_ml import synthgen
from pfa_ml.adversarial import live_graph_embeddings, load_champion_model
from pfa_ml.continuous import archetype_gate
from pfa_ml.features import encode_sequence, encode_tabular
from pfa_ml.registry import Registry
from pfa_ml.train import archetype_stats, auc, load_samples

_EMB_ZEROS = np.zeros(32, dtype=np.float32)


def _scores(model, samples, embeddings):
    """Score every sample; `embeddings`=None is the cold-start path."""
    out = np.empty(len(samples), dtype=np.float64)
    for i, (t, h) in enumerate(samples):
        tab = encode_tabular(t, h)
        if tab.shape[0] > model.tab_dim:
            tab = tab[:model.tab_dim]
        emb = _EMB_ZEROS if embeddings is None else embeddings.get(
            t["member_id"], _EMB_ZEROS)
        out[i] = model.score(tab, encode_sequence(h), emb)
    return out


def _surface(scores, threshold, samples):
    """A5-ring recall + H9 FP rate — the surface the graph context was
    built for (docs/ML-A5-H9.md §1)."""
    a5 = np.array([t.get("archetype") == "A5" for t, _ in samples])
    ring = np.array([t.get("device_id", "").startswith("dev-ring-")
                     for t, _ in samples])
    h9 = np.array([t.get("hn_kind") == "H9" for t, _ in samples])
    flagged = scores >= threshold
    out = {
        "a5_recall": (round(float(flagged[a5].mean()), 4)
                      if a5.any() else None),
        "a5_ring_recall": (round(float(flagged[a5 & ring].mean()), 4)
                           if (a5 & ring).any() else None),
        "a5_ring_support": int((a5 & ring).sum()),
        "h9_fp_rate": (round(float(flagged[h9].mean()), 4)
                       if h9.any() else None),
        "h9_support": int(h9.sum()),
    }
    return out


def evaluate_candidate(reg: Registry, rec: dict, samples, data_dir,
                       y: np.ndarray, arch, val_mask) -> dict:
    """Cold vs live scoring + same-window gate stats for one candidate."""
    model, threshold, meta, vstr = load_champion_model(
        reg, version=rec["version"])
    live = live_graph_embeddings(rec, data_dir)
    cold_scores = _scores(model, samples, None)
    live_scores = (_scores(model, samples, live)
                   if live is not None else cold_scores)
    vy = y[val_mask]
    out = {
        "version": vstr, "threshold": threshold,
        "tab_dim": int(model.tab_dim),
        "gnn_artifact": live is not None,
        "val_auc_cold": round(auc(cold_scores[val_mask], vy), 4),
        "val_auc_live": round(auc(live_scores[val_mask], vy), 4),
        "cold": _surface(cold_scores, threshold, samples),
        "live": _surface(live_scores, threshold, samples),
    }
    out["val_archetype_stats_live"] = archetype_stats(
        live_scores[val_mask], vy, arch[val_mask], threshold)
    return out


def run_graph_context_eval(registry: Registry | None = None,
                           members: int = 800, months: int = 10,
                           seed: int = 4242, min_gain: float = 0.005,
                           out: str | Path | None = None) -> dict:
    reg = registry or Registry()
    champ = reg.get("fraudfusion", "champion")
    chal = reg.get("fraudfusion", "challenger")
    report: dict = {"generated_at": int(time.time()),
                    "dataset": {"members": members, "months": months,
                                "seed": seed},
                    "scoring": "live GNN embeddings from each version's "
                               "own registered gnn.pt over the serving "
                               "graph index (champion on its native "
                               "feature prefix)"}
    if champ is None or chal is None:
        report["degraded"] = True
        report["reason"] = ("champion and challenger must both be "
                            "registered for a gate re-evaluation")
        return report
    g = synthgen.Generator(seed=seed, n_members=members, n_months=months)
    with tempfile.TemporaryDirectory() as tmp:
        g.run(Path(tmp))
        _, _, samples = load_samples(Path(tmp))
        y = np.array([int(t.get("is_fraud", 0)) for t, _ in samples])
        arch = np.array([t.get("archetype") or "" for t, _ in samples])
        max_day = max(t["day"] for t, _ in samples)
        val_mask = np.array([t["day"] >= int(max_day * 0.8)
                             for t, _ in samples])
        results = {
            "champion": evaluate_candidate(reg, champ, samples, tmp,
                                           y, arch, val_mask),
            "challenger": evaluate_candidate(reg, chal, samples, tmp,
                                             y, arch, val_mask),
        }
    report.update(results)
    # ---- the full promotion gate, continuous.py semantics ------------
    c, r = results["champion"], results["challenger"]
    gain = round(r["val_auc_live"] - c["val_auc_live"], 4)
    gate = archetype_gate(r["val_archetype_stats_live"],
                          c["val_archetype_stats_live"])
    auc_ok = gain >= min_gain
    report["gate"] = {"basis": "same-window-live-graph",
                      "champion_window_auc": c["val_auc_live"],
                      "challenger_window_auc": r["val_auc_live"],
                      "auc_gain": gain, "min_gain": min_gain,
                      "auc_ok": auc_ok, "archetype_gate": gate}
    report["promotion_decision"] = {
        "promote": bool(auc_ok and gate["ok"]),
        "reason": ("passes AUC and Wilson-LB gates"
                   if auc_ok and gate["ok"] else
                   ("AUC gain below min_gain" if not auc_ok else
                    f"archetype regression on {gate['regressions']}"))}
    report["degraded"] = False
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
    ap.add_argument("--out",
                    default=str(Registry().root
                                / "graph_context_eval.json"))
    args = ap.parse_args()
    rep = run_graph_context_eval(members=args.members, months=args.months,
                                 seed=args.seed, out=args.out)
    print(json.dumps({"report": args.out,
                      "degraded": rep.get("degraded", False),
                      "gate": rep.get("gate"),
                      "decision": rep.get("promotion_decision")},
                     indent=2, default=str))


if __name__ == "__main__":
    main()

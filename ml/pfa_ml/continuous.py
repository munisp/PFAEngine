"""Continuous training loop driven by platform data.

Cycle (runs on --interval seconds, or once with --once):
  1. extract production Postgres -> parquet lakehouse (falls back to
     synthetic generator when PG is unreachable OR the extract is
     near-empty, tagged data_source honestly)
  2. POISONING GUARD: incoming labeled data must pass sanity checks
     (label-rate bounds, duplicates, feature-distribution PSI vs the last
     accepted batch, label conflicts) — a rejected batch is NOT trained
     on (fail-closed), the cycle is logged and skipped
  3. train challenger model (GNN + FraudFusion + MCMC calibration)
     — the operating threshold is chosen by the Wave 19 cost-model
     policy (pfa_ml.threshold_policy): max(mcmc_threshold,
     cost_threshold), with ML_THRESHOLD_FLOOR as an ops override that
     can only raise the floor; both thresholds and the chosen policy
     are recorded in the model's meta.json
  4. evaluate against the current champion ON THE SAME validation window
     (not its stale recorded metrics) and promote the challenger iff
     (a) fusion_val_auc improves by >= min_gain AND (b) no fraud
     archetype's Wilson lower-bound recall regresses by more than
     ARCHETYPE_MAX_REGRESSION vs the champion on the same window
     (small-n flip guard — a challenger that wins AUC while collapsing
     an archetype the champion caught is NOT promoted)
  5. adversarial evasion report (pfa_ml.adversarial) on the RESULTING
     champion — best-effort, wrapped so a harness failure can never
     crash training; the threshold-policy record is wired into the
     report's extra metrics
  6. drift check on the newest feature window; retrain alert if PSI > 0.25

Every cycle is logged to ml/models/continuous_log.jsonl — an auditable
MLOps trail (who/what/when/why for every model in production).

Env defaults (12-factor; CLI flags override):
  PG_DSN              production Postgres DSN for extraction
  ML_TRAIN_INTERVAL   seconds between cycles (default 86400)
  ML_THRESHOLD_FLOOR  optional ops-mandated minimum decision threshold
                      (overrides the computed policy only when higher)
"""
from __future__ import annotations

import argparse
import json
import os
import time
from pathlib import Path

import numpy as np
import torch

from pfa_ml import synthgen
from pfa_ml.adversarial import poisoning_guard, run_evasion_report
from pfa_ml.models.fraud_fusion import FraudFusion
from pfa_ml.registry import Registry
from pfa_ml.threshold_policy import threshold_floor_from_env
from pfa_ml.train import (archetype_stats, auc, load_samples,
                          run_training)

# Below this many extracted transactions the production extract cannot
# support a training run — fall back to synthetic (honestly tagged).
MIN_EXTRACT_ROWS = 500
# How many accepted samples are kept as the poisoning guard's reference
# distribution for the next cycle.
GUARD_REFERENCE_MAX = 2000
# Promotion gate: maximum allowed drop of an archetype's Wilson-95%
# lower-bound recall vs the champion on the SAME validation window.
# Guards against small-n flips: with support ~30 per archetype a swing
# of ~2 detections moves the point estimate but not the lower bound by
# more than this margin.
ARCHETYPE_MAX_REGRESSION = 0.10


def _acquire_data(dsn: str | None, tenant: str, work: Path) -> dict:
    if dsn:
        try:
            from pfa_ml.extract import extract
            counts = extract(dsn, tenant, work / "lake")
            total = int(counts.get("transactions", 0))
            if total < MIN_EXTRACT_ROWS:
                # Near-empty platform DB (dev/fresh deploy): honest
                # fallback — never train a "production" model on air.
                return {"source": "synthetic-fallback",
                        "reason": f"near-empty extract: {total} rows "
                                  f"< {MIN_EXTRACT_ROWS}"}
            return {"source": "postgres", "counts": counts}
        except Exception as e:  # PG unreachable in dev — honest fallback
            return {"source": "synthetic-fallback", "reason": str(e)}
    g = synthgen.Generator(seed=int(time.time()) % 100_000)
    manifest = g.run(work / "synth")
    manifest["source"] = "synthetic"
    return {"source": "synthetic", "manifest": manifest}


def _synth(data_dir: Path) -> dict:
    g = synthgen.Generator(seed=int(time.time()) % 100_000)
    manifest = g.run(data_dir)
    return manifest


def _guard_reference_path(work: Path) -> Path:
    return work / "guard_reference.json"


def _load_guard_reference(work: Path):
    p = _guard_reference_path(work)
    if not p.exists():
        return None
    try:
        raw = json.loads(p.read_text())
        return [(t, h) for t, h in raw]
    except Exception:  # corrupt reference -> no reference, never crash
        return None


def _save_guard_reference(work: Path, samples) -> None:
    keep = samples[:GUARD_REFERENCE_MAX]
    try:
        _guard_reference_path(work).write_text(
            json.dumps([[t, h] for t, h in keep]))
    except Exception:  # reference persistence must never break a cycle
        pass


def _champion_window_scores(champion: dict, val: dict,
                            data_dir: Path | None = None):
    """Score the CURRENT champion on the challenger's validation window —
    comparing recorded metrics across different datasets would be apples
    to oranges (v1 was recorded on the old easy synthetic distribution).
    Returns (auc, probs, champion_threshold)."""
    # from_state_dict infers the champion's tabular width from its
    # checkpoint. Features are append-only (pfa_ml.features), so when
    # the champion was trained on an older, narrower encoder it is
    # scored on the matching PREFIX of the challenger's wider window —
    # the same window and labels, each model in its native feature
    # space. Anything else would be apples to oranges.
    model = FraudFusion.from_state_dict(torch.load(
        Path(champion["path"]) / "fraudfusion.pt", map_location="cpu",
        weights_only=True))
    model.eval()
    tab = val["tab"]
    if tab.shape[1] != model.tab_dim:
        assert tab.shape[1] > model.tab_dim, (
            "champion expects MORE tabular features than the current "
            "encoder provides — the append-only contract was broken")
        tab = tab[:, :model.tab_dim]
    emb = val["emb"]
    # Wave 28: with heterogeneous GNN towers the challenger's embedding
    # array is NOT a fair input for the champion's fusion (it was
    # trained on its OWN tower's embedding distribution — scoring it on
    # the challenger's tower collapses its per-archetype recall to ~0).
    # Re-embed the window's graph with the champion's OWN registered
    # gnn.pt, applied inductively — the same computation the serving
    # graph index and graph_eval's live gate perform. Falls back to the
    # challenger embeddings only when the champion has no GNN artifact
    # or the window data dir is unavailable.
    gnn_p = Path(champion["path"]) / "gnn.pt"
    if data_dir is not None and gnn_p.exists() and val.get("members"):
        from pfa_ml.graph import FraudGraph
        from pfa_ml.models.gnn import load_gnn
        champ_gnn = load_gnn(torch.load(
            gnn_p, map_location="cpu", weights_only=True))
        g = FraudGraph.build(data_dir, feat_mode=champ_gnn.feat_mode)
        with torch.no_grad():
            e = champ_gnn.embed(torch.as_tensor(g.node_feat),
                                torch.as_tensor(g.edge_index())).numpy()
        emb = np.stack([e[g.member_idx[m]] if m in g.member_idx
                        else np.zeros(32, np.float32)
                        for m in val["members"]]).astype(np.float32)
    with torch.no_grad():
        probs = model(torch.as_tensor(tab),
                      torch.as_tensor(val["seq"]),
                      torch.as_tensor(emb)).numpy()
    meta_p = Path(champion["path"]) / "meta.json"
    meta = json.loads(meta_p.read_text()) if meta_p.exists() else {}
    thr = float(meta.get("threshold",
                         champion["metrics"].get("chosen_threshold",
                                                 champion["metrics"].get(
                                                     "mcmc_threshold",
                                                     0.5))))
    return auc(probs, val["y"]), probs, thr


def archetype_gate(challenger_stats: dict, champion_stats: dict,
                   max_regression: float = ARCHETYPE_MAX_REGRESSION
                   ) -> dict:
    """Small-n flip guard: for every archetype with support on BOTH sides
    of the same validation window, compare Wilson-95% lower bounds.
    A regression of more than `max_regression` blocks promotion even when
    the AUC gate passes. Archetypes present on only one side (or with
    zero support) are skipped — no honest comparison is possible."""
    compared: dict = {}
    regressions: list[str] = []
    for arch, cs in sorted(challenger_stats.items()):
        ps = champion_stats.get(arch)
        if not ps or not cs.get("support") or not ps.get("support"):
            continue
        c_lb = float(cs["wilson95"][0])
        p_lb = float(ps["wilson95"][0])
        delta = round(c_lb - p_lb, 4)
        compared[arch] = {"challenger_lb": round(c_lb, 4),
                          "champion_lb": round(p_lb, 4),
                          "delta": delta,
                          "challenger_support": cs["support"],
                          "champion_support": ps["support"]}
        if delta < -max_regression:
            regressions.append(str(arch))
    return {"ok": not regressions, "regressions": regressions,
            "max_regression": max_regression, "compared": compared,
            "note": "Wilson lower-bound guard vs small-n flips; only "
                    "archetypes with support on both sides are compared"}


def _enrich_meta(reg: Registry, name: str, version: int,
                 extra: dict) -> None:
    """Fold post-hoc metrics (per-archetype recall, adversarial evasion)
    into the registered meta.json and the registry's metrics record.
    Best-effort: enrichment must never fail a cycle."""
    try:
        idx = reg._load()
        rec = idx["models"][name]["versions"][version - 1]
        meta_p = Path(rec["path"]) / "meta.json"
        meta = json.loads(meta_p.read_text())
        meta.setdefault("metrics", {}).update(extra.get("metrics", {}))
        meta.update(extra.get("meta", {}))
        meta_p.write_text(json.dumps(meta, indent=2))
        rec["metrics"].update(extra.get("metrics", {}))
        rec["meta"].update(extra.get("meta", {}))
        reg._save(idx)
    except Exception as e:
        print(f"[continuous] meta enrichment skipped: {e}", flush=True)


def cycle(dsn: str | None, tenant: str, work: Path,
          epochs: int = 8, min_gain: float = 0.005) -> dict:
    reg = Registry()
    acq = _acquire_data(dsn, tenant, work)
    data_dir = work / ("lake" if acq["source"] == "postgres" else "synth")
    if acq["source"] == "synthetic-fallback":
        _synth(data_dir)

    # ---- poisoning guard (fail-closed) --------------------------------
    _, _, samples = load_samples(data_dir)
    reference = _load_guard_reference(work)
    guard = poisoning_guard(samples, reference)
    if not guard["accepted"]:
        record = {"ts": int(time.time()), "data": acq["source"],
                  "poison_rejected": True, "reasons": guard["reasons"]}
        with open(reg.root / "continuous_log.jsonl", "a") as f:
            f.write(json.dumps(record) + "\n")
        return record
    _save_guard_reference(work, samples)

    floor, floor_err = threshold_floor_from_env()
    if floor_err:
        print(f"[continuous] {floor_err}", flush=True)
    result = run_training(data_dir, epochs=epochs, verbose=False,
                          threshold_floor=floor)

    # ---- champion gate on the SAME validation window ------------------
    champion = reg.get("fraudfusion", "champion")
    promoted = False
    gate: dict = {}
    if champion is None:
        reg.promote("fraudfusion", result["version"], "champion")
        promoted = True
        gate = {"basis": "no-champion"}
    else:
        new_auc = result["metrics"]["fusion_val_auc"]
        try:
            champ_auc, champ_probs, champ_thr = _champion_window_scores(
                champion, result["val"], data_dir=data_dir)
            gate = {"basis": "same-window",
                    "champion_window_auc": round(champ_auc, 4)}
            # Wave 19 small-n flip guard: the champion's per-archetype
            # Wilson lower bound on the SAME window at its own operating
            # threshold, vs the challenger's (computed at train time on
            # these same arrays).
            champ_stats = archetype_stats(champ_probs, result["val"]["y"],
                                          result["val"]["archetypes"],
                                          champ_thr)
            agate = archetype_gate(
                result["metrics"]["per_archetype_recall"], champ_stats)
            gate["archetype_gate"] = agate
        except Exception as e:  # champion artifact unreadable -> recorded
            champ_auc = champion["metrics"].get("fusion_val_auc", 0)
            agate = {"ok": True, "regressions": [],
                     "note": "skipped: champion artifact unreadable"}
            gate = {"basis": "recorded-metrics-fallback",
                    "error": str(e),
                    "champion_recorded_auc": champ_auc}
        auc_ok = new_auc >= champ_auc + min_gain
        gate["auc_ok"] = auc_ok
        gate["challenger_window_auc"] = new_auc
        if auc_ok and agate.get("ok", False):
            reg.promote("fraudfusion", champion["version"], "archived")
            reg.promote("fraudfusion", result["version"], "champion")
            promoted = True
        else:
            reg.promote("fraudfusion", result["version"], "challenger")
            if auc_ok and not agate.get("ok", False):
                gate["blocked_reason"] = (
                    "archetype-regression: challenger Wilson lower bound "
                    f"dropped > {ARCHETYPE_MAX_REGRESSION} vs champion on "
                    f"{agate['regressions']} — not promoted despite AUC "
                    "gain (small-n flip guard)")

    # ---- adversarial report (best-effort, never crashes training) -----
    # Refresh the report for the RESULTING champion: the challenger when
    # promoted, otherwise the incumbent (whose artifacts are never
    # touched — report-only refresh).
    adversarial: dict = {}
    rep: dict = {}
    eval_version = result["version"] if promoted else (
        champion["version"] if champion else result["version"])
    try:
        rep = run_evasion_report(
            registry=reg, version=eval_version,
            extra_metrics={"threshold_policy": result["threshold_policy"]})
        adversarial = {
            "report": str(Path(reg.root) / "adversarial_report.json"),
            "evaluated_version": eval_version,
            "overall_evasion": rep.get("evasion", {}).get("overall"),
        }
    except Exception as e:
        adversarial = {"error": str(e)}

    # fold adversarial evasion metrics + honest data provenance into the
    # new version's meta/registry record (per-archetype recall is
    # computed properly at train time — see train.run_training). Evasion
    # metrics are only folded in when the NEW version is the one that was
    # evaluated (i.e. it was promoted); incumbent artifacts are never
    # rewritten.
    extra_metrics: dict = {}
    extra_meta: dict = {"data_source": acq["source"]}
    if acq.get("reason"):
        extra_meta["data_source_reason"] = acq["reason"]
    if adversarial.get("overall_evasion") and \
            eval_version == result["version"]:
        ov = adversarial["overall_evasion"]
        extra_metrics["adversarial_evasion_rate"] = \
            ov.get("best_evasion_rate")
        extra_meta["evasion_by_archetype"] = {
            a: v.get("best_evasion_rate")
            for a, v in rep.get("evasion", {}).items()
            if isinstance(v, dict) and "best_evasion_rate" in v}
    if extra_metrics or extra_meta:
        _enrich_meta(reg, "fraudfusion", result["version"],
                     {"metrics": extra_metrics, "meta": extra_meta})

    record = {"ts": int(time.time()), "data": acq["source"],
              "version": result["version"], "metrics": result["metrics"],
              "threshold_policy": result["threshold_policy"],
              "gate": gate, "promoted_to_champion": promoted,
              "adversarial": adversarial}
    log_p = reg.root / "continuous_log.jsonl"
    with open(log_p, "a") as f:
        f.write(json.dumps(record) + "\n")
    return record


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dsn", default=os.getenv("PG_DSN"))
    ap.add_argument("--tenant", default="dev")
    ap.add_argument("--work", default="/tmp/pfa-ml-work")
    ap.add_argument("--interval", type=int,
                    default=int(os.getenv("ML_TRAIN_INTERVAL", "86400")))
    ap.add_argument("--epochs", type=int, default=8)
    ap.add_argument("--once", action="store_true")
    args = ap.parse_args()
    work = Path(args.work)
    work.mkdir(parents=True, exist_ok=True)
    while True:
        rec = cycle(args.dsn, args.tenant, work, epochs=args.epochs)
        print(json.dumps(rec))
        if args.once:
            break
        time.sleep(args.interval)


if __name__ == "__main__":
    main()

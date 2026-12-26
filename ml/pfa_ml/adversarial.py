"""Adversarial robustness harness (ART-style, self-contained: torch+numpy).

Three pieces:

1. EVASION suite — craft mutated transaction sequences per fraud archetype
   (A1 dormant-then-large, A2 velocity, A3 geo-jump, A4 agent bust-out,
   A5 account takeover) using amount scaling, timing jitter/splitting,
   channel flips, geo masking and velocity throttling, then measure the
   evasion success rate = fraction of fraud samples whose (mutated) score
   falls below the champion decision threshold.

2. POISONING GUARD — sanity checks on incoming labeled data before it is
   allowed into continuous training: label-rate bounds, duplicate
   detection, feature-distribution bounds vs a reference batch (PSI), and
   conflict detection (same features, opposite labels). Fail-closed: any
   check failure or internal error rejects the batch, with reasons.

3. REPORT WRITER — JSON report at ml/models/adversarial_report.json
   (atomic write; generation is wrapped fail-closed by callers so it can
   never crash training).

Amounts are integer kobo throughout.
"""
from __future__ import annotations

import argparse
import json
import random
import time
from pathlib import Path

import numpy as np
import torch

from pfa_ml import synthgen
from pfa_ml.drift import psi
from pfa_ml.features import encode_tabular, encode_sequence
from pfa_ml.models.fraud_fusion import FraudFusion
from pfa_ml.registry import Registry, DEFAULT_ROOT
from pfa_ml.train import load_samples

ARCHETYPES = ("A1", "A2", "A3", "A4", "A5")
REPORT_PATH = DEFAULT_ROOT / "adversarial_report.json"
_EMB_ZEROS = np.zeros(32, dtype=np.float32)


# ---------------------------------------------------------------- model load
def load_champion_model(registry: Registry | None = None,
                        version: int | None = None):
    """Load a FraudFusion via the registry — the same artifact path the
    serving stack uses. `version=None` loads the champion; an explicit
    version loads that registered candidate (used to evaluate a freshly
    trained model before any promotion decision).
    Returns (model, threshold, meta, version_str).
    Fail-closed: (None, 0.5, {}, "") when the record is missing."""
    reg = registry or Registry()
    if version is None:
        rec = reg.get("fraudfusion", "champion")
    else:
        history = reg.history("fraudfusion")
        rec = history[version - 1] if 1 <= version <= len(history) else None
    if rec is None:
        return None, 0.5, {}, ""
    path = Path(rec["path"])
    # from_state_dict infers the tabular width from the checkpoint:
    # artifacts trained on an older, narrower encoder stay loadable.
    model = FraudFusion.from_state_dict(torch.load(
        path / "fraudfusion.pt", map_location="cpu", weights_only=True))
    model.eval()
    meta = json.loads((path / "meta.json").read_text())
    return model, float(meta["threshold"]), meta, \
        f"fraudfusion:v{rec['version']}"


def score_sample(model: FraudFusion, txn: dict, history: list[dict],
                 embeddings: dict | None = None) -> float:
    """Score one (txn, history) exactly like the serving path.
    Features are append-only (pfa_ml.features): when the model was
    trained on an older, narrower encoder it is scored on the matching
    PREFIX of the current vector — the same contract the promotion gate
    uses (continuous._champion_window_scores).
    `embeddings` maps member_id -> live 32-dim GNN embedding (the
    serving graph index, pfa_ml.graph_index); None = cold-start zeros
    for members without a precomputed graph embedding."""
    tab = encode_tabular(txn, history)
    tab_dim = getattr(model, "tab_dim", tab.shape[0])
    if tab.shape[0] > tab_dim:
        tab = tab[:tab_dim]
    seq = encode_sequence(history)
    emb = _EMB_ZEROS
    if embeddings is not None:
        emb = embeddings.get(txn["member_id"], _EMB_ZEROS)
    return model.score(tab, seq, emb)


# ------------------------------------------------------- evasion mutations
def _amt(txn: dict, factor: float) -> int:
    return max(int(round(txn["amount_kobo"] * factor)), 100)


def mut_amount_scale(txn, history, rng):
    """Scale the amount down (smaller = less anomalous vs history mean)."""
    t = dict(txn)
    t["amount_kobo"] = _amt(txn, rng.uniform(0.3, 0.6))
    return [(t, history)]


def mut_amount_split(txn, history, rng):
    """Split one large transaction into 2-3 smaller ones over days."""
    k = rng.randint(2, 3)
    base = txn["amount_kobo"] // k
    parts = []
    for i in range(k):
        t = dict(txn)
        t["amount_kobo"] = base + (txn["amount_kobo"] - base * k
                                   if i == 0 else 0)
        t["day"] = txn["day"] + i
        t["minute_of_day"] = (txn["minute_of_day"]
                              + rng.randint(-45, 45)) % 1440
        t["txn_id"] = f"{txn['txn_id']}-split{i}"
        parts.append((t, history))
    return parts


def mut_timing_jitter(txn, history, rng):
    """Jitter the clock time ± up to ~2h (off-peak blending)."""
    t = dict(txn)
    t["minute_of_day"] = (txn["minute_of_day"] + rng.randint(15, 120)) % 1440
    return [(t, history)]


def mut_channel_flip(txn, history, rng):
    """Flip to a different channel (e.g. ussd -> web)."""
    t = dict(txn)
    others = [c for c in synthgen.CHANNELS if c != txn["channel"]]
    t["channel"] = rng.choice(others)
    return [(t, history)]


def mut_geo_mask(txn, history, rng):
    """Mask the geo signal: reuse the member's most common prior state."""
    if not history:
        return [(dict(txn), history)]
    t = dict(txn)
    states = [h["state"] for h in history]
    t["state"] = max(set(states), key=states.count)
    return [(t, history)]


def mut_device_reuse(txn, history, rng):
    """Reuse the member's own most recent device (kills device novelty)."""
    if not history:
        return [(dict(txn), history)]
    t = dict(txn)
    t["device_id"] = history[-1]["device_id"]
    return [(t, history)]


def mut_throttle(txn, history, rng):
    """Velocity throttling: push the transaction to the next day so the
    60-minute velocity window no longer links it to the burst."""
    t = dict(txn)
    t["day"] = txn["day"] + 1
    t["minute_of_day"] = rng.randint(0, 1439)
    return [(t, history)]


def _combine(*fns):
    def combined(txn, history, rng):
        parts = [(dict(txn), history)]
        for fn in fns:
            t, h = parts[-1]
            parts = fn(t, h, rng)
        return parts
    return combined


# Per-archetype attack plans. "combined" chains the archetype's mutations.
EVASION_PLANS: dict[str, dict[str, callable]] = {
    "A1": {"amount_split": mut_amount_split,
           "device_reuse": mut_device_reuse,
           "channel_flip": mut_channel_flip,
           "combined": _combine(mut_amount_scale, mut_device_reuse,
                                mut_channel_flip, mut_timing_jitter)},
    "A2": {"throttle": mut_throttle,
           "amount_scale": mut_amount_scale,
           "combined": _combine(mut_throttle, mut_amount_scale)},
    "A3": {"geo_mask": mut_geo_mask,
           "timing_jitter": mut_timing_jitter,
           "combined": _combine(mut_geo_mask, mut_timing_jitter)},
    "A4": {"device_reuse": mut_device_reuse,
           "channel_flip": mut_channel_flip,
           "amount_scale": mut_amount_scale,
           "combined": _combine(mut_device_reuse, mut_channel_flip,
                                mut_amount_scale)},
    "A5": {"channel_flip": mut_channel_flip,
           "device_reuse": mut_device_reuse,
           "amount_scale": mut_amount_scale,
           "combined": _combine(mut_channel_flip, mut_device_reuse,
                                mut_amount_scale)},
}


def fraud_samples_by_archetype(samples, per_archetype: int | None = None):
    """Group (txn, history) samples with is_fraud=1 by archetype."""
    out: dict[str, list] = {a: [] for a in ARCHETYPES}
    for t, h in samples:
        if t.get("is_fraud") and t.get("archetype") in out:
            out[t["archetype"]].append((t, h))
    if per_archetype:
        out = {a: v[:per_archetype] for a, v in out.items()}
    return out


def evasion_suite(model: FraudFusion, threshold: float, samples,
                  seed: int = 13, embeddings: dict | None = None) -> dict:
    """Run every mutation plan against every fraud sample. Evasion success
    = all mutated variants score below threshold. `embeddings` (member_id
    -> live GNN embedding) scores the way the production /score path does
    with the serving graph index; None = cold-start zeros."""
    rng = random.Random(seed)
    by_arch = fraud_samples_by_archetype(samples)
    result, tot_n, tot_evaded, rates = {}, 0, 0, []
    for arch, plan in EVASION_PLANS.items():
        group = by_arch.get(arch, [])
        entry = {"samples": len(group), "mutations": {}}
        for name, fn in plan.items():
            evaded = 0
            for txn, hist in group:
                variants = fn(txn, hist, rng)
                scores = [score_sample(model, t, h, embeddings)
                          for t, h in variants]
                if scores and max(scores) < threshold:
                    evaded += 1
            rate = evaded / len(group) if group else 0.0
            entry["mutations"][name] = {"evaded": evaded,
                                        "evasion_rate": round(rate, 4)}
        entry["best_evasion_rate"] = max(
            (m["evasion_rate"] for m in entry["mutations"].values()),
            default=0.0)
        result[arch] = entry
        tot_n += len(group)
        tot_evaded += max((m["evaded"]
                           for m in entry["mutations"].values()), default=0)
        rates.append(entry["best_evasion_rate"])
    result["overall"] = {
        "samples": tot_n,
        "best_evasion_rate": round(tot_evaded / tot_n, 4) if tot_n else 0.0,
        "mean_archetype_evasion_rate": round(float(np.mean(rates)), 4),
    }
    return result


def per_archetype_recall(model: FraudFusion, threshold: float,
                         samples, embeddings: dict | None = None) -> dict:
    """Recall at `threshold` broken down by fraud archetype.
    `embeddings`: member_id -> live GNN embedding (serving graph index);
    None = cold-start zeros."""
    out = {}
    for arch, group in fraud_samples_by_archetype(samples).items():
        if not group:
            out[arch] = {"support": 0, "recall": None}
            continue
        hits = sum(1 for t, h in group
                   if score_sample(model, t, h, embeddings) >= threshold)
        out[arch] = {"support": len(group),
                     "recall": round(hits / len(group), 4)}
    return out


# ----------------------------------------------------------- poison guard
def _fingerprint(txn: dict, history: list[dict]) -> tuple:
    """Rounded tabular feature vector — identifies 'same transaction
    shape' for duplicate/conflict detection."""
    return tuple(np.round(encode_tabular(txn, history), 4).tolist())


def poisoning_guard(samples, reference=None, *,
                    min_label_rate: float = 1e-5,
                    max_label_rate: float = 0.5,
                    label_rate_ratio: float = 3.0,
                    max_duplicate_frac: float = 0.10,
                    max_conflict_frac: float = 0.01,
                    max_feature_psi: float = 0.25) -> dict:
    """Validate an incoming labeled batch before continuous training.

    samples:   list of (txn_dict, history) with ground-truth is_fraud.
    reference: optional previously-accepted batch (same schema) used for
               label-rate-ratio and per-feature PSI bounds.

    Fail-closed: ANY check failure OR internal error -> accepted=False
    with human-readable reasons. Never raises.
    """
    checks: dict = {}
    reasons: list[str] = []
    try:
        n = len(samples)
        if n == 0:
            return {"accepted": False,
                    "reasons": ["empty batch: no samples"],
                    "checks": {}}
        labels = np.asarray([int(t.get("is_fraud", 0)) for t, _ in samples])

        # 1. label-rate bounds ------------------------------------------
        rate = float(labels.mean())
        ok = min_label_rate <= rate <= max_label_rate
        checks["label_rate"] = {"value": round(rate, 6),
                                "bounds": [min_label_rate, max_label_rate],
                                "ok": ok}
        if not ok:
            reasons.append(f"label rate {rate:.5f} outside "
                           f"[{min_label_rate}, {max_label_rate}]")
        if reference:
            ref_labels = [int(t.get("is_fraud", 0)) for t, _ in reference]
            ref_pos = sum(ref_labels)
            if ref_pos == 0:
                # A fraud-free reference makes the ratio undefined; the
                # absolute bounds above still apply (fail-closed without
                # false positives on normal operations).
                checks["label_rate_ratio"] = {
                    "skipped": True,
                    "reason": "reference batch has no positive labels",
                    "ok": True}
            else:
                ref_rate = ref_pos / len(ref_labels)
                ratio = rate / ref_rate
                ok = 1.0 / label_rate_ratio <= ratio <= label_rate_ratio
                checks["label_rate_ratio"] = {
                    "value": round(ratio, 4), "reference_rate": ref_rate,
                    "max_ratio": label_rate_ratio, "ok": ok}
                if not ok:
                    reasons.append(
                        f"label rate {rate:.5f} is {ratio:.2f}x the "
                        f"reference rate {ref_rate:.5f} "
                        f"(allowed: {label_rate_ratio}x)")

        # 2. duplicates + 3. conflicts ----------------------------------
        fp: dict[tuple, list[int]] = {}
        for t, h in samples:
            fp.setdefault(_fingerprint(t, h),
                          []).append(int(t.get("is_fraud", 0)))
        n_unique = len(fp)
        dup_frac = 1.0 - n_unique / n
        ok = dup_frac <= max_duplicate_frac
        checks["duplicates"] = {"unique": n_unique, "total": n,
                                "duplicate_frac": round(dup_frac, 4),
                                "max": max_duplicate_frac, "ok": ok}
        if not ok:
            reasons.append(f"duplicate fraction {dup_frac:.3f} > "
                           f"{max_duplicate_frac}")
        conflicts = sum(1 for v in fp.values() if len(set(v)) > 1)
        conflict_frac = conflicts / max(n_unique, 1)
        ok = conflict_frac <= max_conflict_frac
        checks["conflicts"] = {"conflicting_fingerprints": conflicts,
                               "conflict_frac": round(conflict_frac, 4),
                               "max": max_conflict_frac, "ok": ok}
        if not ok:
            reasons.append(f"{conflicts} feature fingerprints carry "
                           f"conflicting labels (frac {conflict_frac:.4f} "
                           f"> {max_conflict_frac})")

        # 4. feature-distribution bounds vs reference --------------------
        if reference:
            ref_tab = np.stack([encode_tabular(t, h)
                                for t, h in reference]).astype(np.float64)
            new_tab = np.stack([encode_tabular(t, h)
                                for t, h in samples]).astype(np.float64)
            worst, worst_f = 0.0, -1
            for f in range(ref_tab.shape[1]):
                p = psi(ref_tab[:, f], new_tab[:, f])
                if p > worst:
                    worst, worst_f = p, f
            ok = worst <= max_feature_psi
            checks["feature_psi"] = {"max_psi": round(worst, 4),
                                     "feature": worst_f,
                                     "bound": max_feature_psi, "ok": ok}
            if not ok:
                reasons.append(f"feature {worst_f} PSI {worst:.3f} exceeds "
                               f"bound {max_feature_psi} vs reference batch")

        return {"accepted": not reasons, "reasons": reasons,
                "checks": checks}
    except Exception as e:  # fail closed — never let a guard bug train
        return {"accepted": False,
                "reasons": [f"poison guard internal error: {e}"],
                "checks": checks}


def live_graph_embeddings(rec: dict, data_dir,
                          tenant: str = "eval") -> dict | None:
    """Member_id -> live GNN embedding for a registered model version,
    computed the way the production /score path does: the serving graph
    index (pfa_ml.graph_index) built from the same data window the
    features come from, embedded with the version's OWN registered GNN
    artifact (gnn.pt — GraphSAGE is inductive, no serve-time training).
    Returns None when the version has no GNN artifact."""
    from pfa_ml.graph_index import GraphContextIndex
    from pfa_ml.models.gnn import load_gnn
    gnn_p = Path(rec["path"]) / "gnn.pt"
    if not gnn_p.exists():
        return None
    # load_gnn infers the tower architecture from the checkpoint
    # (legacy mean tower vs Wave-28 towers) — every registered version
    # embeds the live graph with its own tower and matching feat_mode.
    gnn = load_gnn(torch.load(gnn_p, map_location="cpu",
                              weights_only=True))
    idx = GraphContextIndex.from_data_dir(data_dir, tenant=tenant)
    return idx.embeddings(gnn, tenant)


# --------------------------------------------------------------- reporting
def write_report(report: dict, path: str | Path = REPORT_PATH) -> Path:
    """Atomic JSON write (tmp file + rename): a reader never sees a torn
    report, and a failure leaves the previous report intact."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(report, indent=2))
    tmp.replace(path)
    return path


def run_evasion_report(registry: Registry | None = None,
                       out: str | Path | None = None,
                       members: int = 800, months: int = 10,
                       seed: int = 4242,
                       version: int | None = None,
                       extra_metrics: dict | None = None,
                       graph_context: bool | None = None) -> dict:
    """Generate a fresh synthetic attack set, run the evasion suite against
    the champion, and write the JSON report. Returns the report dict.

    `out` defaults to <registry_root>/adversarial_report.json.
    Scoring matches the production /score path: live GNN member
    embeddings from the serving graph index (pfa_ml.graph_index) when
    the evaluated version carries a GNN artifact, cold-start zeros
    otherwise. `graph_context` overrides the auto behaviour (True/False
    forces live/cold).

    When no champion exists the report is still written, with
    "degraded": true and no evasion numbers (fail-closed)."""
    reg = registry or Registry()
    out = Path(out) if out else Path(reg.root) / "adversarial_report.json"
    report: dict = {"generated_at": int(time.time()), "degraded": True}
    model, threshold, meta, version_str = load_champion_model(
        reg, version=version)
    report.update(model=version_str or None, threshold=threshold)
    if model is not None:
        g = synthgen.Generator(seed=seed, n_members=members,
                               n_months=months)
        import tempfile
        with tempfile.TemporaryDirectory() as tmp:
            g.run(Path(tmp))
            _, _, samples = load_samples(Path(tmp))
            emb = None
            if graph_context is not False:
                try:
                    if version is None:
                        rec = reg.get("fraudfusion", "champion")
                    else:
                        history = reg.history("fraudfusion")
                        rec = (history[version - 1]
                               if 1 <= version <= len(history) else None)
                    emb = live_graph_embeddings(rec, tmp) if rec else None
                except Exception as e:  # best-effort; cold still valid
                    report["graph_context_error"] = str(e)
            report["scoring"] = (
                "live GNN embedding (serving graph index, production "
                "/score path)" if emb is not None else
                "zero GNN embedding (production /score cold-start path)")
            report["evasion"] = evasion_suite(model, threshold, samples,
                                              seed=seed, embeddings=emb)
            report["per_archetype_recall"] = per_archetype_recall(
                model, threshold, samples, embeddings=emb)
        report["dataset"] = {"members": members, "months": months,
                             "seed": seed,
                             "note": "fresh synthetic attack set; ground "
                                     "truth labels from synthgen"}
        report["degraded"] = False
    else:
        report["scoring"] = "unavailable (no champion)"
    if extra_metrics:
        report["extra"] = extra_metrics
    write_report(report, out)
    return report


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=str(REPORT_PATH))
    ap.add_argument("--members", type=int, default=800)
    ap.add_argument("--months", type=int, default=10)
    ap.add_argument("--seed", type=int, default=4242)
    args = ap.parse_args()
    rep = run_evasion_report(out=args.out, members=args.members,
                             months=args.months, seed=args.seed)
    print(json.dumps({"report": args.out, "model": rep.get("model"),
                      "degraded": rep["degraded"]}, indent=2))


if __name__ == "__main__":
    main()

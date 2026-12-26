"""CPU inference service for the fraud models.

Endpoints:
  GET  /healthz          -> {"status": "ok", "champion": "fraudfusion:vN"}
  POST /score            -> {"score": 0.0-1.0, "threshold": t, "flagged": bool,
                             "model": "fraudfusion:vN", "arm": "champion"}
  GET  /registry         -> registry contents
  POST /reload           -> reload champion from registry
  GET  /metrics          -> Prometheus text exposition (no client lib):
                             pfa_ml_score_total{result}
                             pfa_ml_score_latency_seconds (histogram)
                             pfa_ml_champion_version{version}
                             pfa_ml_drift_psi
                             pfa_ml_ab_split{variant}

Request body for /score:
  {"member_id": "...", "txn": {<transaction fields>},
   "history": [<prior txns>]}
Optional "gnn_embedding": explicit 32-dim override; otherwise the GNN
tower input comes from the LIVE serving graph index
(pfa_ml.graph_index, seeded from ML_GRAPH_DATA_DIR and updated by every
scored txn) — the response's "gnn" field reports "override" | "live" |
"cold" | "unavailable". "cold" is the honest zero for a member with no
observed history.

Fail-closed: if no champion is registered, every response has
"degraded": true and the Go client falls back to the rules engine.
CPU-only inference: models are small; torch.set_num_threads(4).

Auth: all endpoints except /healthz require "Authorization: Bearer
$ML_SERVICE_TOKEN" when that env var is set (the model registry must not
be anonymously readable/writable). Unset = dev mode with a loud warning;
ML_AUTH_REQUIRED=true or ENV=production with no token refuses to start
(fail-closed).
"""
from __future__ import annotations

import argparse
import collections
import hmac
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import torch

from pfa_ml.abtest import ABExperiment
from pfa_ml.drift import psi
from pfa_ml.features import encode_tabular, encode_sequence
from pfa_ml.graph_index import GraphContextIndex
from pfa_ml.models.fraud_fusion import FraudFusion
from pfa_ml.models.gnn import load_gnn
from pfa_ml.registry import Registry

torch.set_num_threads(4)

# ---------------------------------------------------------------- bearer auth
TOKEN_ENV = "ML_SERVICE_TOKEN"


def _auth_required() -> bool:
    return (os.environ.get("ML_AUTH_REQUIRED", "").lower() == "true"
            or os.environ.get("ENV", "").lower() == "production")


def _auth_or_exit() -> None:
    """Startup gate: fail closed when auth is mandatory but unconfigured."""
    if os.environ.get(TOKEN_ENV, ""):
        print("[ml-serve] bearer auth ENABLED (ML_SERVICE_TOKEN set)", flush=True)
        return
    if _auth_required():
        print("[ml-serve] FATAL: ML_SERVICE_TOKEN is unset but auth is "
              "required (ML_AUTH_REQUIRED=true or ENV=production); "
              "refusing to start", file=sys.stderr, flush=True)
        sys.exit(1)
    print("[ml-serve] WARNING: ML_SERVICE_TOKEN unset — all endpoints are "
          "UNAUTHENTICATED (dev mode only)", flush=True)


def _authorized(headers) -> bool:
    """True when no token is configured (dev) or the bearer token matches."""
    token = os.environ.get(TOKEN_ENV, "")
    if not token:
        return True
    h = headers.get("Authorization", "")
    if not h.startswith("Bearer "):
        return False
    return hmac.compare_digest(h[len("Bearer "):].strip(), token)


_lock = threading.Lock()
_state = {"model": None, "threshold": 0.5, "version": None, "meta": {},
          "gnn": None}
_ab = ABExperiment("fraud-fusion-v1", challenger_pct=10)

# ------------------------------------------------------- graph context
# Serving-time device<->member index (pfa_ml.graph_index): closes the
# documented cold-start gap where /score zeroed the GNN tower input
# (docs/ML-A5-H9.md §5). Seeded from ML_GRAPH_DATA_DIR (the same data
# source the features come from: synthetic window jsonl, or the
# lakehouse parquet from pfa_ml.extract in PG mode), then kept LIVE:
# every scored txn (and its history) is observed into the index, so an
# existing device shared across members produces real neighbor
# embeddings while a genuinely unseen member keeps the honest zero.
# ML_GRAPH_TENANT scopes the index (no cross-tenant leak).
_graph_index = GraphContextIndex()
_graph_tenant = os.environ.get("ML_GRAPH_TENANT", "dev")


def init_graph_context(data_dir: str | None = None) -> bool:
    """Seed the serving graph index. Returns True when a data source was
    loaded; otherwise the index starts empty and fills from /score
    traffic (cold start is then the honest zero for unseen members)."""
    global _graph_index, _graph_tenant
    data_dir = data_dir or os.environ.get("ML_GRAPH_DATA_DIR")
    if not data_dir:
        return False
    try:
        idx = GraphContextIndex.from_data_dir(data_dir,
                                              tenant=_graph_tenant)
    except Exception as e:  # fail-open: serving works cold, never down
        print(f"[ml-serve] WARNING: graph context load failed ({e}); "
              "starting cold", flush=True)
        return False
    with _lock:
        _graph_index = idx
    print(f"[ml-serve] graph context loaded from {data_dir} "
          f"(tenant={_graph_tenant}, members={len(idx.members)}, "
          f"devices={len(idx.device_members)})", flush=True)
    return True


def _live_gnn_embedding(member_id: str, txn: dict,
                        history: list[dict]) -> tuple[np.ndarray, str]:
    """GNN embedding for /score from the live graph index.

    Returns (embedding, source) where source is "live" (member known to
    the graph), "cold" (genuinely unseen member — the honest zero), or
    "unavailable" (no GNN artifact for the serving version — legacy
    fallback to zeros). The embedding reflects the graph state BEFORE
    this txn; the txn and its history are observed into the index AFTER
    the lookup, so first-seen members get the honest cold zero on this
    request while their device edges link up for subsequent scores."""
    with _lock:
        gnn = _state["gnn"]
    cold = not _graph_index.known_member(member_id,
                                         tenant=_graph_tenant)
    if cold or gnn is None:
        emb = np.zeros(32, dtype=np.float32)
        source = "unavailable" if gnn is None else "cold"
    else:
        emb, _ = _graph_index.member_embedding(
            member_id, gnn, tenant=_graph_tenant)
        source = "live"
    # observe history edges (the member's own device footprint) and the
    # current txn — the index is what lets an EXISTING device with
    # history produce real cross-member neighbor features on the next
    # score.
    for h in history:
        _graph_index.observe_txn(member_id, h.get("device_id"),
                                 tenant=_graph_tenant)
    _graph_index.observe_txn(member_id, txn.get("device_id"),
                             tenant=_graph_tenant)
    return emb, source

# ------------------------------------------------------------- monitoring
# In-memory Prometheus-style metrics (no client lib; plain-text
# exposition rendered by hand). Counters/histograms are process-local —
# scrape one ml-serve replica at a time or aggregate in Prometheus.
_LATENCY_BUCKETS = (0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5)
_metrics = {
    "score_total": {"flagged": 0, "ok": 0, "degraded": 0},
    "latency_buckets": [0] * (len(_LATENCY_BUCKETS) + 1),  # +Inf last
    "latency_count": 0,
    "latency_sum": 0.0,
    "ab": {"champion": 0, "challenger": 0},
    "drift_psi": 0.0,
}
# Rolling feature window for drift detection (drift.psi): the first
# _DRIFT_REF_N scored rows are frozen as the reference distribution;
# afterwards the max per-feature PSI of the newest rows vs that reference
# is recomputed every _DRIFT_EVERY scores.
_DRIFT_REF_N = 200
_DRIFT_EVERY = 50
_feat_window: collections.deque = collections.deque(maxlen=1000)
_feat_reference: np.ndarray | None = None


def _observe_result(result: str, arm: str | None,
                    latency_s: float | None) -> None:
    with _lock:
        _metrics["score_total"][result] = \
            _metrics["score_total"].get(result, 0) + 1
        if arm in _metrics["ab"]:
            _metrics["ab"][arm] += 1
        if latency_s is not None:
            _metrics["latency_count"] += 1
            _metrics["latency_sum"] += latency_s
            for i, b in enumerate(_LATENCY_BUCKETS):
                if latency_s <= b:
                    _metrics["latency_buckets"][i] += 1
                    break
            else:
                _metrics["latency_buckets"][-1] += 1


def _observe_features(tab: np.ndarray) -> None:
    """Feed the drift monitor and periodically recompute the PSI gauge.

    Cheap enough for CPU serving: PSI over 20 features on <=200-row
    windows every 50 scores."""
    global _feat_reference
    recompute = False
    with _lock:
        _feat_window.append(np.asarray(tab, dtype=np.float64))
        n = len(_feat_window)
        if _feat_reference is None and n >= _DRIFT_REF_N:
            _feat_reference = np.asarray(
                [list(r) for r in list(_feat_window)[:_DRIFT_REF_N]])
        recompute = (_feat_reference is not None
                     and n >= _DRIFT_REF_N + _DRIFT_EVERY
                     and n % _DRIFT_EVERY == 0)
        if recompute:
            recent = np.asarray(
                [list(r) for r in list(_feat_window)[-_DRIFT_REF_N:]])
            worst = max(psi(_feat_reference[:, f], recent[:, f])
                        for f in range(_feat_reference.shape[1]))
            _metrics["drift_psi"] = round(float(worst), 4)


def render_metrics() -> str:
    """Prometheus text exposition format (v0.0.4)."""
    with _lock:
        m = {k: (dict(v) if isinstance(v, dict) else v)
             for k, v in _metrics.items()}
        m["latency_buckets"] = list(_metrics["latency_buckets"])
        version = _state["version"]
    lines = [
        "# HELP pfa_ml_score_total Total /score requests by result.",
        "# TYPE pfa_ml_score_total counter",
    ]
    for result in ("flagged", "ok", "degraded"):
        lines.append(f'pfa_ml_score_total{{result="{result}"}} '
                     f'{m["score_total"].get(result, 0)}')
    lines += [
        "# HELP pfa_ml_score_latency_seconds /score inference latency.",
        "# TYPE pfa_ml_score_latency_seconds histogram",
    ]
    cumulative = 0
    for i, b in enumerate(_LATENCY_BUCKETS):
        cumulative += m["latency_buckets"][i]
        lines.append(f'pfa_ml_score_latency_seconds_bucket{{le="{b}"}} '
                     f"{cumulative}")
    cumulative += m["latency_buckets"][-1]
    lines.append('pfa_ml_score_latency_seconds_bucket{le="+Inf"} '
                 f"{cumulative}")
    lines.append(f'pfa_ml_score_latency_seconds_sum '
                 f'{m["latency_sum"]:.6f}')
    lines.append(f'pfa_ml_score_latency_seconds_count '
                 f'{m["latency_count"]}')
    lines += [
        "# HELP pfa_ml_champion_version Champion model version "
        "(labels carry the version; value is 1 when a champion is live).",
        "# TYPE pfa_ml_champion_version gauge",
        f'pfa_ml_champion_version{{version="{version or "none"}"}} '
        f'{1 if version else 0}',
        "# HELP pfa_ml_drift_psi Latest max-feature PSI of the rolling "
        "score window vs its reference distribution.",
        "# TYPE pfa_ml_drift_psi gauge",
        f'pfa_ml_drift_psi {m["drift_psi"]}',
        "# HELP pfa_ml_ab_split Scores served per A/B variant.",
        "# TYPE pfa_ml_ab_split gauge",
    ]
    for variant in ("champion", "challenger"):
        lines.append(f'pfa_ml_ab_split{{variant="{variant}"}} '
                     f'{m["ab"].get(variant, 0)}')
    return "\n".join(lines) + "\n"


def load_champion(reg: Registry | None = None) -> bool:
    reg = reg or Registry()
    rec = reg.get("fraudfusion", "champion")
    if rec is None:
        return False
    path = rec["path"]
    # from_state_dict infers the tabular width from the checkpoint so a
    # champion trained on an older (narrower) encoder still loads after
    # the feature set grows (append-only contract, pfa_ml.features).
    model = FraudFusion.from_state_dict(torch.load(
        f"{path}/fraudfusion.pt", map_location="cpu", weights_only=True))
    model.eval()
    # The version's GNN artifact powers serving-time graph embeddings
    # (pfa_ml.graph_index). GraphSAGE is inductive: the trained weights
    # embed the live serving graph without any serve-time training.
    # Older versions without gnn.pt degrade to the legacy zero path.
    gnn = None
    gnn_p = f"{path}/gnn.pt"
    if os.path.exists(gnn_p):
        # load_gnn infers the tower architecture from the checkpoint
        # (legacy mean tower vs Wave-28 towers) so every registered
        # version keeps loading through this one path.
        gnn = load_gnn(torch.load(gnn_p, map_location="cpu",
                                  weights_only=True))
    meta = json.loads(open(f"{path}/meta.json").read())
    with _lock:
        _state.update(model=model, threshold=meta["threshold"],
                      version=f"fraudfusion:v{rec['version']}", meta=meta,
                      gnn=gnn)
    return True


class Handler(BaseHTTPRequestHandler):
    def _json(self, code: int, body: dict):
        b = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def log_message(self, *a):  # quiet
        pass

    def _text(self, code: int, body: str, content_type: str):
        b = body.encode()
        self.send_response(code)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def do_GET(self):
        if self.path == "/healthz":
            self._json(200, {"status": "ok", "champion": _state["version"],
                             "degraded": _state["model"] is None})
        elif self.path == "/metrics":
            # Operational metrics only (no registry contents) — public like
            # /healthz so Prometheus can scrape without the service token.
            self._text(200, render_metrics(),
                       "text/plain; version=0.0.4; charset=utf-8")
        elif self.path == "/registry":
            if not _authorized(self.headers):
                self._json(401, {"error": "unauthorized: bearer token required"})
                return
            self._json(200, Registry()._load())
        else:
            self._json(404, {"error": "not found"})

    def do_POST(self):
        if not _authorized(self.headers):
            self._json(401, {"error": "unauthorized: bearer token required"})
            return
        n = int(self.headers.get("Content-Length", 0))
        body = json.loads(self.rfile.read(n) or b"{}")
        if self.path == "/reload":
            ok = load_champion()
            self._json(200, {"reloaded": ok, "champion": _state["version"]})
            return
        if self.path != "/score":
            self._json(404, {"error": "not found"})
            return
        with _lock:
            model, threshold, version = (_state["model"],
                                         _state["threshold"],
                                         _state["version"])
        if model is None:
            _observe_result("degraded", None, None)
            self._json(200, {"degraded": True, "score": None,
                             "reason": "no champion model registered"})
            return
        txn, hist = body["txn"], body.get("history") or []
        tab = encode_tabular(txn, hist)
        # Append-only contract (pfa_ml.features): a champion trained on
        # an older, narrower encoder is scored on the matching PREFIX of
        # the current feature vector (same rule as the promotion gate).
        tab_dim = getattr(model, "tab_dim", tab.shape[0])
        score_tab = tab[:tab_dim] if tab.shape[0] > tab_dim else tab
        seq = encode_sequence(hist)
        member_id = body.get("member_id", "anon")
        if "gnn_embedding" in body:
            # explicit override (e.g. nightly batch pipeline supplies the
            # embedding) — wins over the live index
            gnn_emb = np.asarray(body["gnn_embedding"], dtype=np.float32)
            gnn_source = "override"
        else:
            gnn_emb, gnn_source = _live_gnn_embedding(member_id, txn,
                                                      hist)
        t0 = time.perf_counter()
        score = model.score(score_tab, seq, gnn_emb)
        latency = time.perf_counter() - t0
        arm = _ab.arm(member_id)
        flagged = score >= threshold
        _observe_result("flagged" if flagged else "ok", arm, latency)
        _observe_features(tab)
        self._json(200, {"score": round(score, 6), "threshold": threshold,
                         "flagged": flagged, "model": version,
                         "arm": arm, "gnn": gnn_source, "degraded": False})


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8077)
    args = ap.parse_args()
    _auth_or_exit()
    init_graph_context()
    load_champion()
    srv = ThreadingHTTPServer(("0.0.0.0", args.port), Handler)
    print(f"[ml-serve] listening :{args.port} champion={_state['version']}")
    srv.serve_forever()


if __name__ == "__main__":
    main()

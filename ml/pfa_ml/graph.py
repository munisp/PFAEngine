"""Member-employer-agent-device graph construction for the GNN.

Node types share one index space:
  members:   0 .. M-1
  employers: M .. M+E-1
  agents:    M+E .. M+E+A-1
  devices:   M+E+A .. end
Edges (undirected, stored both directions):
  member -[employed_by]-> employer
  member -[onboarded_by]-> agent
  txn    -[on_device]-> device  (folded to member-device edges)
Fraud label propagation target: member nodes.
"""
from __future__ import annotations

import json
from pathlib import Path

import numpy as np


class FraudGraph:
    def __init__(self):
        self.member_idx: dict[str, int] = {}
        self.ent_idx: dict[str, int] = {}
        self.edges: list[tuple[int, int]] = []
        self.node_feat: np.ndarray | None = None
        self.member_labels: np.ndarray | None = None

    @classmethod
    def build(cls, data_dir: str | Path,
              feat_mode: str = "base") -> "FraudGraph":
        data_dir = Path(data_dir)
        members = [json.loads(l) for l in
                   open(data_dir / "members.jsonl")]
        txns = [json.loads(l) for l in
                open(data_dir / "transactions.jsonl")]
        return cls.from_records(members, txns, feat_mode=feat_mode)

    @classmethod
    def from_records(cls, members: list[dict],
                     txns: list[dict],
                     feat_mode: str = "base") -> "FraudGraph":
        """Build from in-memory records (same schema as the jsonl window).
        Shared by build() (training) and pfa_ml.graph_index (serving), so
        node features and edge construction can never drift between the
        two paths.

        feat_mode "base"  — the legacy 7-dim features (Wave 17 layout).
        feat_mode "struct" — Wave 28 (docs/ML-V8.md): 10 dims, the base
        layout plus three structural columns aimed at the A5-ring
        representation gap (mean-aggregation GraphSAGE cannot recover
        device-sharing structure inductively):
          idx 7 device employer-diversity  — distinct employers among
              the device's member neighbours / member count. Ring
              devices pool unrelated victims (~1.0); family/agent-shared
              devices collapse (<<1).
          idx 8 device neighbour homogeneity — fraction of member pairs
              on the device sharing an employer or agent (~0 for rings,
              ~1 for H3-family / H4-agent sharing — the Wave-27
              confound).
          idx 9 member max-device-sharing — log1p(max member-count over
              the member's devices)/log1p(32): the raw ring signal
              (Wave 27 measured it at AUC 0.932 on A5-ring vs H9) made
              available at the member node's own input.
        All three are computable from any graph snapshot at train OR
        serve time through this one construction, so the tower stays
        inductive and train/serve-consistent."""
        assert feat_mode in ("base", "struct")
        g = cls()
        g.feat_mode = feat_mode
        for i, m in enumerate(members):
            g.member_idx[m["member_id"]] = i
        offset = len(members)
        for e in sorted({m[k] for m in members
                         for k in ("employer_id", "agent_id") if m.get(k)}
                        | {t["device_id"] for t in txns}):
            g.ent_idx[e] = offset
            offset += 1
        n_nodes = offset
        fraud_by_member: dict[str, int] = {m["member_id"]: 0 for m in members}
        for t in txns:
            mi = g.member_idx[t["member_id"]]
            di = g.ent_idx[t["device_id"]]
            g.edges.append((mi, di))
            g.edges.append((di, mi))
            if t.get("is_fraud"):
                fraud_by_member[t["member_id"]] = 1
        for m in members:
            mi = g.member_idx[m["member_id"]]
            for key in ("employer_id", "agent_id"):
                eid = m.get(key)
                if not eid:  # serving graphs may lack employer/agent
                    continue
                ei = g.ent_idx[eid]
                g.edges.append((mi, ei))
                g.edges.append((ei, mi))
        # node features: [is_member, is_employer, is_agent, is_device,
        #                 log_salary, micro, degree]
        dim = 10 if feat_mode == "struct" else 7
        feat = np.zeros((n_nodes, dim), dtype=np.float32)
        for m in members:
            i = g.member_idx[m["member_id"]]
            feat[i, :7] = [1, 0, 0, 0,
                           np.log1p(m["salary_monthly_kobo"] / 100.0) / 12.0,
                           1.0 if m["micro_pension"] else 0.0, 0]
        for e, i in g.ent_idx.items():
            pref = e.split("-", 1)[0]
            feat[i, :7] = [0, 1.0 if pref == "emp" else 0,
                           1.0 if pref == "agt" else 0,
                           1.0 if pref.startswith("dev") else 0,
                           0, 0, 0]
        deg = np.zeros(n_nodes, dtype=np.float32)
        for a, _ in g.edges:
            deg[a] += 1
        feat[:, 6] = np.log1p(deg) / 6.0
        if feat_mode == "struct":
            _structural_features(
                g, members, feat,
                dev_ids={t["device_id"] for t in txns})
        g.node_feat = feat
        g.member_labels = np.asarray(
            [fraud_by_member[m["member_id"]] for m in members],
            dtype=np.int64)
        return g

    def edge_index(self) -> np.ndarray:
        return np.asarray(self.edges, dtype=np.int64).T  # (2, E)

    def member_ids(self) -> list[str]:
        inv = sorted(self.member_idx.items(), key=lambda kv: kv[1])
        return [k for k, _ in inv]


def _structural_features(g: "FraudGraph", members: list[dict],
                         feat: np.ndarray,
                         dev_ids: set[str]) -> None:
    """Wave-28 structural columns (idx 7-9) — see from_records. Pure
    function of the graph topology and member attributes; identical at
    train and serve time (shared construction). `dev_ids` distinguishes
    device entities from employer/agent entities regardless of id
    naming (PG device ids are opaque client tokens, not `dev-*`)."""
    rec_by_id = {m["member_id"]: m for m in members}
    # build member->device adjacency directly from edges (member nodes
    # occupy 0..n_members-1; the device side is identified by dev_ids,
    # NOT by id prefix, so employer/agent nodes are never mistaken for
    # devices)
    n_members = len(g.member_idx)
    inv = {i: k for k, i in g.member_idx.items()}
    ent_inv = {i: k for k, i in g.ent_idx.items()}
    # distinct members per device (matches the serving semantics of
    # pfa_ml.graph_index.device_sharing — a set, not a txn count)
    dev_of: dict[int, set[int]] = {}
    member_devs: dict[int, set[int]] = {}
    for a, b in g.edges:
        if a < n_members <= b and ent_inv.get(b) in dev_ids:
            dev_of.setdefault(b, set()).add(a)
            member_devs.setdefault(a, set()).add(b)
    for di, ms in dev_of.items():
        # device nodes only (member-device edges); employer/agent nodes
        # never appear on the right side of these pairs by construction
        recs = [rec_by_id.get(inv[m], {}) for m in ms]
        emps = [r.get("employer_id") or "" for r in recs]
        agts = [r.get("agent_id") or "" for r in recs]
        cnt = len(ms)
        distinct_emp = len({e for e in emps if e})
        feat[di, 7] = distinct_emp / max(cnt, 1)
        if cnt >= 2:
            pairs = shared = 0
            for i in range(cnt):
                for j in range(i + 1, cnt):
                    pairs += 1
                    if (emps[i] and emps[i] == emps[j]) or \
                            (agts[i] and agts[i] == agts[j]):
                        shared += 1
            feat[di, 8] = shared / pairs
    for mi, devs in member_devs.items():
        max_cnt = max((len(dev_of[d]) for d in devs), default=0)
        feat[mi, 9] = np.log1p(max_cnt) / np.log1p(32.0)

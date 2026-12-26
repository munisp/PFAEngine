"""Serving-time graph context: a lightweight device<->member index that
lets /score compute REAL GNN neighbor features instead of the documented
cold-start zeros (docs/ML-A5-H9.md §5).

The index mirrors the same member-employer-agent-device graph the GNN
tower is trained on (pfa_ml.graph.FraudGraph), but is maintainable
incrementally at serving time:

  observe_member()  upserts member attributes (employer/agent/salary)
  observe_txn()     adds a member--device edge (idempotent)

Data sources (same origin the tabular/sequence features come from):
  * synthetic mode: the same generation window — members.jsonl /
    transactions.jsonl under the synth/lake dir (from_data_dir).
  * PG mode: the lakehouse parquet written by pfa_ml.extract. Since
    Wave 26 (migration 0042) the extract CARRIES a device_id column:
    NULL on the employer-remittance contribution stream (no device
    context exists there, honestly) and the OPTIONAL client-supplied
    opaque id on the member-facing money paths (instant rail top-ups,
    micropension withdrawals). Edges form only from non-NULL rows;
    pre-Wave-26 rows and fail-open captures stay member-only, and
    device-sharing edges also accrue from /score traffic itself (every
    scored txn is observed into the index).

Cold-start honesty: a member/device with no observed history yields the
genuine zero embedding (member_embedding returns zeros and reports
cold=True). An EXISTING member/device with history produces a real
embedding from the live graph.

Tenancy: every node key is namespaced per tenant; build_graph(tenant)
only ever materialises that tenant's subgraph — no cross-tenant leak.

Embeddings are computed with the REGISTERED GNN artifact of the serving
model version (models/fraudfusion/vN/gnn.pt) — GraphSAGE is inductive,
so the trained weights embed the live graph without any serve-time
training (no transductive label leak).
"""
from __future__ import annotations

import json
from pathlib import Path

import numpy as np
import torch

from pfa_ml.graph import FraudGraph

EMB_DIM = 32


class GraphContextIndex:
    def __init__(self):
        # node keys are (tenant, raw_id) tuples — tenant-isolated by
        # construction even when one process serves many tenants.
        self.members: dict[tuple[str, str], dict] = {}
        self.device_members: dict[tuple[str, str], set[tuple[str, str]]] = {}
        self.member_devices: dict[tuple[str, str], set[tuple[str, str]]] = {}
        # keyed by (tenant, feat_mode) since Wave 28
        self._emb_cache: dict[tuple[str, str], dict[str, np.ndarray]] = {}
        self._dirty: set[str] = set()

    # ------------------------------------------------------------ ingest
    def observe_member(self, member_id: str, *, tenant: str = "dev",
                       employer_id: str = "", agent_id: str = "",
                       salary_monthly_kobo: int = 0,
                       micro_pension: bool = False) -> None:
        key = (tenant, member_id)
        if key in self.members:
            # keep the richest record: never blank out known attributes
            rec = self.members[key]
            rec["employer_id"] = employer_id or rec["employer_id"]
            rec["agent_id"] = agent_id or rec["agent_id"]
            rec["salary_monthly_kobo"] = (salary_monthly_kobo
                                          or rec["salary_monthly_kobo"])
            rec["micro_pension"] = micro_pension or rec["micro_pension"]
        else:
            self.members[key] = {
                "member_id": member_id,
                "employer_id": employer_id,
                "agent_id": agent_id,
                "salary_monthly_kobo": salary_monthly_kobo,
                "micro_pension": micro_pension,
            }
        self._dirty.add(tenant)

    def observe_txn(self, member_id: str, device_id: str | None,
                    *, tenant: str = "dev") -> bool:
        """Add a member--device edge. Returns True when the graph changed
        (new edge), False when the edge was already known."""
        if not device_id:
            return False
        m, d = (tenant, member_id), (tenant, device_id)
        if m not in self.members:
            self.observe_member(member_id, tenant=tenant)
        members = self.device_members.setdefault(d, set())
        if m in members:
            return False
        members.add(m)
        self.member_devices.setdefault(m, set()).add(d)
        self._dirty.add(tenant)
        return True

    @classmethod
    def from_data_dir(cls, data_dir: str | Path,
                      tenant: str = "dev") -> "GraphContextIndex":
        """Build from the same data source the features come from.

        Synthetic window: members.jsonl + transactions.jsonl.
        Lakehouse (PG extract): members.parquet + transactions.parquet
        (via pfa_ml.extract — since Wave 26 the transactions parquet
        carries a device_id column that is NULL on the remittance stream
        and set on member-facing captures; older parquets may lack the
        column entirely, in which case only member nodes load and device
        edges arrive via observe_txn at /score time).
        """
        data_dir = Path(data_dir)
        idx = cls()
        if (data_dir / "members.jsonl").exists():
            members = [json.loads(l)
                       for l in open(data_dir / "members.jsonl")]
            txns = [json.loads(l)
                    for l in open(data_dir / "transactions.jsonl")]
        else:
            import pyarrow.parquet as pq
            members = pq.read_table(
                data_dir / "members.parquet").to_pylist()
            txns = pq.read_table(
                data_dir / "transactions.parquet").to_pylist()
        for m in members:
            idx.observe_member(
                m["member_id"], tenant=tenant,
                employer_id=m.get("employer_id") or "",
                agent_id=m.get("agent_id") or "",
                salary_monthly_kobo=int(
                    m.get("salary_monthly_kobo") or 0),
                micro_pension=bool(m.get("micro_pension") or False))
        for t in txns:
            idx.observe_txn(t["member_id"], t.get("device_id"),
                            tenant=tenant)
        return idx

    # ------------------------------------------------------------ lookup
    def known_member(self, member_id: str, *, tenant: str = "dev") -> bool:
        return (tenant, member_id) in self.members

    def known_device(self, device_id: str, *, tenant: str = "dev") -> bool:
        return (tenant, device_id) in self.device_members

    def members_on_device(self, device_id: str,
                          *, tenant: str = "dev") -> set[str]:
        """Raw member ids observed on this device, this tenant only."""
        return {m for _, m in
                self.device_members.get((tenant, device_id), set())}

    def devices_of(self, member_id: str,
                   *, tenant: str = "dev") -> set[str]:
        """Raw device ids this member has used, this tenant only."""
        return {d for _, d in
                self.member_devices.get((tenant, member_id), set())}

    def device_sharing(self, device_id: str,
                       *, tenant: str = "dev") -> int:
        """How many members share this device (ring signal)."""
        return len(self.device_members.get((tenant, device_id), set()))

    # -------------------------------------------------------- embeddings
    def build_graph(self, tenant: str = "dev",
                    feat_mode: str = "base") -> FraudGraph:
        """Materialise this tenant's subgraph as a FraudGraph (same node
        features as training — construction is shared via
        FraudGraph.from_records). feat_mode matches the GNN tower's
        expected node-feature layout (Wave 28: legacy towers take
        "base", structural towers take "struct")."""
        members = [dict(rec) for (t, _), rec in self.members.items()
                   if t == tenant]
        txns = [{"member_id": m, "device_id": d, "is_fraud": 0}
                for (t, d), ms in self.device_members.items() if t == tenant
                for _, m in ms]
        return FraudGraph.from_records(members, txns, feat_mode=feat_mode)

    def embeddings(self, gnn, tenant: str = "dev"
                   ) -> dict[str, np.ndarray]:
        """Raw member id -> 32-dim GNN embedding for the live graph.
        Cached per (tenant, feature mode); recomputed only after the
        index changed. The feature mode comes from the tower itself
        (`gnn.feat_mode`) so a legacy (7-dim) and a Wave-28 structural
        (10-dim) tower can never be fed the wrong node features."""
        mode = getattr(gnn, "feat_mode", "base")
        key = (tenant, mode)
        if key in self._emb_cache and tenant not in self._dirty:
            return self._emb_cache[key]
        if tenant in self._dirty:
            # the graph changed: every cached mode for this tenant is
            # stale, not just the one being recomputed
            self._emb_cache = {k: v for k, v in self._emb_cache.items()
                               if k[0] != tenant}
        g = self.build_graph(tenant, feat_mode=mode)
        if not g.member_idx:
            self._emb_cache[key] = {}
        else:
            with torch.no_grad():
                e = gnn.embed(torch.as_tensor(g.node_feat),
                              torch.as_tensor(g.edge_index())).numpy()
            self._emb_cache[key] = {
                mid: e[i] for mid, i in g.member_idx.items()}
        self._dirty.discard(tenant)
        return self._emb_cache[key]

    def member_embedding(self, member_id: str, gnn, *,
                         tenant: str = "dev") -> tuple[np.ndarray, bool]:
        """(embedding, cold). cold=True is the GENUINE zero: the member
        has no observed history in this tenant's graph. An existing
        member always gets its live-graph embedding."""
        if not self.known_member(member_id, tenant=tenant):
            return np.zeros(EMB_DIM, dtype=np.float32), True
        emb = self.embeddings(gnn, tenant).get(member_id)
        if emb is None:  # pragma: no cover - known member, empty graph
            return np.zeros(EMB_DIM, dtype=np.float32), True
        return emb.astype(np.float32, copy=False), False

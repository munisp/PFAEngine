"""GraphSAGE-style GNN over the member-employer-agent-device graph.

Pure PyTorch (no torch_geometric) so it runs anywhere CPU-only:
  h_v^{k+1} = ReLU( W_self h_v^k + W_neigh mean_{u in N(v)} h_u^k )
Two layers -> 32-dim node embedding; member embeddings feed FraudFusion
and a standalone member-level fraud classifier (used for graph analytics).

Wave 28 (docs/ML-V8.md): the legacy mean-aggregation tower
(GraphSAGEFraud) cannot carry the A5-ring device-sharing signal
inductively (Wave 27 measured member-embedding band AUC ~0.58-0.67
where the raw structural signal measures 0.932). GraphSAGEFraudV2
attacks the REPRESENTATION directly, along three axes:
  (a) multi-pooling aggregation (mean+max+sum concatenated) — sum keeps
      degree magnitude that mean divides away;
  (b) attention-weighted aggregation (GAT-style single head) — learns
      which neighbours matter instead of averaging them;
  (c) richer node inputs via the "struct" feature mode
      (pfa_ml.graph.FraudGraph.from_records feat_mode="struct"):
      device-neighbour employer diversity / homogeneity and member
      max-device-sharing, the exact ring-vs-family confound;
  (d) JumpingKnowledge-style concatenation of both layer outputs.
Backwards compatibility: legacy artifacts keep loading — load_gnn
infers the architecture from the state_dict (mirrors
FraudFusion.from_state_dict), and every model exposes `feat_mode` so
train and serve build the graph with matching node features.
"""
from __future__ import annotations

import torch
from torch import nn

FEAT_DIM = 7
STRUCT_FEAT_DIM = 10
HID = 32


class SAGELayer(nn.Module):
    def __init__(self, in_dim: int, out_dim: int):
        super().__init__()
        self.self_w = nn.Linear(in_dim, out_dim)
        self.neigh_w = nn.Linear(in_dim, out_dim)

    def forward(self, x: torch.Tensor, edge_index: torch.Tensor) -> torch.Tensor:
        n = x.size(0)
        src, dst = edge_index[0], edge_index[1]
        agg = torch.zeros_like(x)
        agg.index_add_(0, dst, x[src])
        deg = torch.zeros(n, device=x.device)
        deg.index_add_(0, dst, torch.ones_like(dst, dtype=torch.float))
        agg = agg / deg.clamp(min=1).unsqueeze(1)
        return torch.relu(self.self_w(x) + self.neigh_w(agg))


class SAGELayerMP(nn.Module):
    """Multi-pooling GraphSAGE layer (Wave-28 candidate a): the
    neighbourhood aggregation is concat(mean, max, sum). Mean loses
    degree magnitude (a ring device's 3-member neighbourhood averages
    exactly like an own device's 1-member one); sum preserves it, max
    preserves the sharpest single neighbour signal."""

    def __init__(self, in_dim: int, out_dim: int):
        super().__init__()
        self.self_w = nn.Linear(in_dim, out_dim)
        self.neigh_w = nn.Linear(in_dim * 3, out_dim)

    def forward(self, x: torch.Tensor, edge_index: torch.Tensor) -> torch.Tensor:
        n = x.size(0)
        src, dst = edge_index[0], edge_index[1]
        tot = torch.zeros_like(x)
        tot.index_add_(0, dst, x[src])
        deg = torch.zeros(n, device=x.device)
        deg.index_add_(0, dst, torch.ones_like(dst, dtype=torch.float))
        mean = tot / deg.clamp(min=1).unsqueeze(1)
        # max-pool over neighbours; isolated nodes get their own vector
        neg = torch.full_like(x, float("-inf"))
        neg.index_reduce_(0, dst, x[src], "amax")
        mx = torch.where(torch.isinf(neg), x, neg)
        agg = torch.cat([mean, mx, tot], dim=-1)
        return torch.relu(self.self_w(x) + self.neigh_w(agg))


class SAGELayerAttn(nn.Module):
    """Attention-weighted aggregation (Wave-28 candidate b): GAT-style
    single-head attention over neighbours — the layer learns which
    neighbours carry signal instead of averaging them uniformly."""

    def __init__(self, in_dim: int, out_dim: int):
        super().__init__()
        self.self_w = nn.Linear(in_dim, out_dim)
        self.neigh_w = nn.Linear(in_dim, out_dim)
        self.att_src = nn.Linear(in_dim, 1)
        self.att_dst = nn.Linear(in_dim, 1)

    def forward(self, x: torch.Tensor, edge_index: torch.Tensor) -> torch.Tensor:
        n = x.size(0)
        src, dst = edge_index[0], edge_index[1]
        # per-edge attention logit, softmaxed within each destination
        logit = (self.att_src(x[src]) + self.att_dst(x[dst])).squeeze(-1)
        logit = torch.nn.functional.leaky_relu(logit, 0.2)
        # numerically stable segment softmax over dst
        seg_max = torch.full((n,), float("-inf"), device=x.device)
        seg_max.index_reduce_(0, dst, logit, "amax")
        seg_max = torch.where(torch.isinf(seg_max),
                              torch.zeros_like(seg_max), seg_max)
        w = torch.exp(logit - seg_max[dst])
        denom = torch.zeros(n, device=x.device)
        denom.index_add_(0, dst, w)
        alpha = w / denom[dst].clamp(min=1e-9)
        agg = torch.zeros_like(x)
        agg.index_add_(0, dst, x[src] * alpha.unsqueeze(-1))
        return torch.relu(self.self_w(x) + self.neigh_w(agg))


_LAYERS = {"mean": SAGELayer, "mps": SAGELayerMP, "attn": SAGELayerAttn}


class GraphSAGEFraud(nn.Module):
    def __init__(self, in_dim: int = FEAT_DIM, emb_dim: int = 32):
        super().__init__()
        self.l1 = SAGELayer(in_dim, HID)
        self.l2 = SAGELayer(HID, emb_dim)
        self.member_head = nn.Sequential(
            nn.Linear(emb_dim, 16), nn.ReLU(), nn.Linear(16, 1))
        self.emb_dim = emb_dim
        self.in_dim = in_dim
        self.feat_mode = "struct" if in_dim == STRUCT_FEAT_DIM else "base"
        self.arch = "sage"

    def embed(self, x: torch.Tensor, edge_index: torch.Tensor) -> torch.Tensor:
        return self.l2(self.l1(x, edge_index), edge_index)

    def forward(self, x: torch.Tensor, edge_index: torch.Tensor,
                member_idx: torch.Tensor) -> torch.Tensor:
        """Fraud probability for the member nodes at member_idx."""
        emb = self.embed(x, edge_index)
        return torch.sigmoid(self.member_head(emb[member_idx])).squeeze(-1)


class GraphSAGEFraudV2(nn.Module):
    """Wave-28 representation tower: configurable aggregation
    (`pooling`: "mean" | "mps" | "attn"), optional structural node
    features (in_dim=STRUCT_FEAT_DIM -> feat_mode "struct"), optional
    JumpingKnowledge-style concatenation of both layer outputs
    (`jk=True`: h1 and h2 are concatenated and projected back to
    emb_dim, so early-layer device-degree signal is not diluted by the
    second mean pass)."""

    def __init__(self, in_dim: int = FEAT_DIM, emb_dim: int = 32,
                 pooling: str = "mps", jk: bool = False):
        super().__init__()
        layer = _LAYERS[pooling]
        self.l1 = layer(in_dim, HID)
        self.l2 = layer(HID, emb_dim)
        self.jk = jk
        if jk:
            self.jk_proj = nn.Linear(HID + emb_dim, emb_dim)
        self.member_head = nn.Sequential(
            nn.Linear(emb_dim, 16), nn.ReLU(), nn.Linear(16, 1))
        self.emb_dim = emb_dim
        self.in_dim = in_dim
        self.pooling = pooling
        self.feat_mode = "struct" if in_dim == STRUCT_FEAT_DIM else "base"
        self.arch = (f"sage_{pooling}"
                     f"{'_struct' if self.feat_mode == 'struct' else ''}"
                     f"{'_jk' if jk else ''}")

    def embed(self, x: torch.Tensor, edge_index: torch.Tensor) -> torch.Tensor:
        h1 = self.l1(x, edge_index)
        h2 = self.l2(h1, edge_index)
        if self.jk:
            return torch.relu(self.jk_proj(torch.cat([h1, h2], dim=-1)))
        return h2

    def forward(self, x: torch.Tensor, edge_index: torch.Tensor,
                member_idx: torch.Tensor) -> torch.Tensor:
        """Fraud probability for the member nodes at member_idx."""
        emb = self.embed(x, edge_index)
        return torch.sigmoid(self.member_head(emb[member_idx])).squeeze(-1)


def make_gnn(arch: str = "sage") -> nn.Module:
    """Instantiate a GNN tower by architecture name. "sage" is the
    legacy Wave-17 mean tower (kept for backwards compat); the Wave-28
    candidates are "sage_mps" (a), "sage_attn" (b), the "_struct"
    variants (c — 10-dim structural node features) and "_jk" (d)."""
    if arch == "sage":
        return GraphSAGEFraud()
    parts = arch.split("_")
    # sage[_mps|_attn][_struct][_jk]
    pooling = "mean"
    rest = parts[1:]
    if rest and rest[0] in ("mps", "attn"):
        pooling = rest.pop(0)
    struct = "struct" in rest
    jk = "jk" in rest
    return GraphSAGEFraudV2(
        in_dim=STRUCT_FEAT_DIM if struct else FEAT_DIM,
        pooling=pooling, jk=jk)


def load_gnn(state: dict) -> nn.Module:
    """Rebuild the correct GNN class from a state_dict — the
    FraudFusion.from_state_dict contract for the graph tower, so legacy
    artifacts (v1..v7 mean towers) and Wave-28 towers load through one
    path (serve.py / adversarial.py / embed.py)."""
    in_dim = int(state["l1.self_w.weight"].shape[1])
    neigh_in = int(state["l1.neigh_w.weight"].shape[1])
    attn = "l1.att_src.weight" in state
    jk = "jk_proj.weight" in state
    # Legacy towers were only ever trained on the 7-dim base layout;
    # a plain-mean checkpoint on the 10-dim struct layout is a Wave-28
    # "sage_struct" tower (same keys, different contract).
    if in_dim == FEAT_DIM and neigh_in == in_dim and not attn and not jk:
        model = GraphSAGEFraud(in_dim=in_dim)
    else:
        pooling = "attn" if attn else ("mps" if neigh_in == in_dim * 3
                                       else "mean")
        model = GraphSAGEFraudV2(in_dim=in_dim, pooling=pooling, jk=jk)
    model.load_state_dict(state)
    model.eval()
    return model


# Default architecture for NEW training runs (pfa_ml.train). Wave 28:
# the measured winner of the representation ablation (docs/ML-V8.md —
# multi-pooling (a) + structural features (c) beat attention (b) and
# JK (d) on the A5-ring band, 3 init seeds, seed-4242 attack set);
# the registry keeps every older artifact loadable via load_gnn
# regardless of what the default is.
DEFAULT_ARCH = "sage_mps_struct"

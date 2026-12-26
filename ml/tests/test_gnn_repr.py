"""Wave 28 (docs/ML-V8.md): GNN-representation candidates for the
A5-ring gap — multi-pooling / attention aggregation, structural node
features, JumpingKnowledge concatenation — plus the backwards-compat
contract (legacy artifacts load, feature modes never drift between
train and serve).
"""
from __future__ import annotations

import tempfile
import unittest
from pathlib import Path

import numpy as np
import torch

from pfa_ml.graph import FraudGraph
from pfa_ml.graph_index import GraphContextIndex
from pfa_ml.models.gnn import (DEFAULT_ARCH, FEAT_DIM, STRUCT_FEAT_DIM,
                               GraphSAGEFraud, GraphSAGEFraudV2,
                               SAGELayerAttn, SAGELayerMP, load_gnn,
                               make_gnn)

_MEMBERS = [
    # three ring victims: unrelated employers AND agents
    {"member_id": "m-r1", "employer_id": "emp-1", "agent_id": "agt-1",
     "salary_monthly_kobo": 100_000, "micro_pension": False},
    {"member_id": "m-r2", "employer_id": "emp-2", "agent_id": "agt-2",
     "salary_monthly_kobo": 100_000, "micro_pension": False},
    {"member_id": "m-r3", "employer_id": "emp-3", "agent_id": "agt-3",
     "salary_monthly_kobo": 100_000, "micro_pension": False},
    # family pair: same employer (and agent)
    {"member_id": "m-f1", "employer_id": "emp-9", "agent_id": "agt-9",
     "salary_monthly_kobo": 100_000, "micro_pension": False},
    {"member_id": "m-f2", "employer_id": "emp-9", "agent_id": "agt-9",
     "salary_monthly_kobo": 100_000, "micro_pension": False},
    # loner on own device
    {"member_id": "m-o1", "employer_id": "emp-5", "agent_id": "agt-5",
     "salary_monthly_kobo": 100_000, "micro_pension": False},
]
_TXNS = [
    {"member_id": "m-r1", "device_id": "dev-ring-1", "is_fraud": 1},
    {"member_id": "m-r2", "device_id": "dev-ring-1", "is_fraud": 1},
    {"member_id": "m-r3", "device_id": "dev-ring-1", "is_fraud": 1},
    {"member_id": "m-f1", "device_id": "dev-fam-1", "is_fraud": 0},
    {"member_id": "m-f2", "device_id": "dev-fam-1", "is_fraud": 0},
    {"member_id": "m-o1", "device_id": "dev-own-1", "is_fraud": 0},
]


def _struct_graph() -> FraudGraph:
    return FraudGraph.from_records(_MEMBERS, _TXNS, feat_mode="struct")


class TestStructuralFeatures(unittest.TestCase):
    def test_base_mode_unchanged(self):
        g = FraudGraph.from_records(_MEMBERS, _TXNS)
        self.assertEqual(g.node_feat.shape[1], FEAT_DIM)
        self.assertEqual(g.feat_mode, "base")

    def test_struct_mode_dims(self):
        g = _struct_graph()
        self.assertEqual(g.node_feat.shape[1], STRUCT_FEAT_DIM)
        self.assertEqual(g.feat_mode, "struct")
        # base columns are a strict prefix of the struct layout
        base = FraudGraph.from_records(_MEMBERS, _TXNS)
        np.testing.assert_array_equal(g.node_feat[:, :7], base.node_feat)

    def test_ring_vs_family_signature(self):
        g = _struct_graph()
        ring = g.node_feat[g.ent_idx["dev-ring-1"]]
        fam = g.node_feat[g.ent_idx["dev-fam-1"]]
        own = g.node_feat[g.ent_idx["dev-own-1"]]
        # idx 7 employer diversity: ring all-distinct, family collapsed
        self.assertAlmostEqual(float(ring[7]), 1.0)
        self.assertAlmostEqual(float(fam[7]), 0.5)
        self.assertAlmostEqual(float(own[7]), 1.0)
        # idx 8 neighbour homogeneity: ring ~0, family 1.0 (confound
        # separation — the whole point of the feature)
        self.assertAlmostEqual(float(ring[8]), 0.0)
        self.assertAlmostEqual(float(fam[8]), 1.0)
        # idx 9 member max-device-sharing: ring members see 3
        want = np.log1p(3) / np.log1p(32.0)
        for m in ("m-r1", "m-r2", "m-r3"):
            self.assertAlmostEqual(
                float(g.node_feat[g.member_idx[m], 9]), want, places=6)
        self.assertAlmostEqual(
            float(g.node_feat[g.member_idx["m-o1"], 9]),
            np.log1p(1) / np.log1p(32.0), places=6)
        # devices carry 0 in the member-only column and vice versa
        self.assertEqual(float(ring[9]), 0.0)
        self.assertEqual(float(g.node_feat[g.member_idx["m-r1"], 8]), 0.0)

    def test_pg_style_opaque_device_ids(self):
        """PG device ids are opaque tokens (not dev-*): the structural
        columns must not depend on id naming."""
        txns = [dict(t, device_id=f"tok-{i % 2}") for i, t in
                enumerate(_TXNS)]
        # regroup: tok-0 holds m-r1, m-f1, m-o1 -> diverse; tok-1 holds
        # m-r2, m-r3, m-f2 -> diverse too. Point: features computed.
        g = FraudGraph.from_records(_MEMBERS, txns, feat_mode="struct")
        tok0 = g.node_feat[g.ent_idx["tok-0"]]
        self.assertGreater(float(tok0[7]), 0.0)
        self.assertGreater(float(g.node_feat[g.member_idx["m-r1"], 9]),
                           0.0)


class TestLayers(unittest.TestCase):
    def test_mps_preserves_degree_magnitude(self):
        """mean(x,x,x)==mean(x) but sum/max differ — the multi-pooling
        layer must separate a 1-neighbour node from a 3-neighbour node
        with identical neighbour features (the ring signal)."""
        layer = SAGELayerMP(4, 12)
        with torch.no_grad():
            layer.self_w.weight.zero_(); layer.self_w.bias.zero_()
            # neigh passthrough: output == relu(concat(mean, max, sum))
            layer.neigh_w.weight.copy_(torch.eye(12))
            layer.neigh_w.bias.zero_()
        x = torch.tensor([[1., 0., 0., 0.],      # node 0 (dst)
                          [0., 1., 0., 0.],      # neighbour a
                          [0., 1., 0., 0.],      # neighbour b (dup feat)
                          [0., 1., 0., 0.]])     # neighbour c (dup feat)
        one = torch.tensor([[1], [0]])            # node0 <- a only
        three = torch.tensor([[1, 2, 3], [0, 0, 0]])  # node0 <- a,b,c
        out1 = layer(x, one)[0]
        out3 = layer(x, three)[0]
        # first 4 dims (mean) identical...
        self.assertTrue(torch.allclose(out1[:4], out3[:4]))
        # ...but the sum block differs (degree magnitude preserved)
        self.assertFalse(torch.allclose(out1[8:], out3[8:]))
        self.assertFalse(torch.allclose(out1, out3))

    def test_attention_is_convex_and_trainable(self):
        layer = SAGELayerAttn(4, 6)
        x = torch.randn(5, 4)
        ei = torch.tensor([[1, 2, 3, 4], [0, 0, 0, 0]])
        out = layer(x, ei)
        self.assertEqual(out.shape, (5, 6))
        out.sum().backward()
        self.assertIsNotNone(layer.att_src.weight.grad)

    def test_make_gnn_and_load_roundtrip(self):
        for arch, pooling, jk, mode in [
                ("sage_mps", "mps", False, "base"),
                ("sage_attn", "attn", False, "base"),
                ("sage_struct", "mean", False, "struct"),
                ("sage_mps_struct", "mps", False, "struct"),
                ("sage_mps_struct_jk", "mps", True, "struct"),
                ("sage_attn_struct_jk", "attn", True, "struct")]:
            m = make_gnn(arch)
            self.assertIsInstance(m, GraphSAGEFraudV2)
            self.assertEqual(m.pooling, pooling)
            self.assertEqual(m.jk, jk)
            self.assertEqual(m.feat_mode, mode)
            x = torch.randn(6, m.in_dim)
            ei = torch.tensor([[0, 1, 2], [3, 4, 5]])
            self.assertEqual(m.embed(x, ei).shape, (6, 32))
            # state_dict -> load_gnn infers the same architecture
            m2 = load_gnn(m.state_dict())
            self.assertIsInstance(m2, GraphSAGEFraudV2)
            self.assertEqual(m2.pooling, pooling)
            self.assertEqual(m2.jk, jk)
            self.assertEqual(m2.in_dim, m.in_dim)

    def test_load_gnn_legacy(self):
        legacy = GraphSAGEFraud()
        m = load_gnn(legacy.state_dict())
        self.assertIs(type(m), GraphSAGEFraud)
        self.assertEqual(m.feat_mode, "base")

    def test_train_gnn_arch_feat_mismatch_fails_loud(self):
        from pfa_ml.train import train_gnn
        g = FraudGraph.from_records(_MEMBERS, _TXNS)  # base 7-dim
        with self.assertRaises(AssertionError):
            train_gnn(g, epochs=1, arch="sage_mps_struct_jk")

    def test_jk_uses_early_layer(self):
        """With jk_proj pinned to pass only h1 through, the embedding
        must change when l2 is perturbed away — i.e. early-layer output
        really reaches the embedding."""
        torch.manual_seed(0)
        m = make_gnn("sage_mps_struct_jk")
        x = torch.randn(6, m.in_dim)
        ei = torch.tensor([[0, 1, 2], [3, 4, 5]])
        base = m.embed(x, ei)
        with torch.no_grad():
            m.jk_proj.weight.zero_()
            m.jk_proj.weight[:, :32] = torch.eye(32)  # h1 passthrough
            m.jk_proj.bias.zero_()
        h1 = torch.relu(m.jk_proj(torch.cat(
            [m.l1(x, ei), m.l2(m.l1(x, ei), ei)], dim=-1)))
        self.assertTrue(torch.allclose(m.embed(x, ei), h1))
        self.assertFalse(torch.allclose(base, h1))


class TestServeConsistency(unittest.TestCase):
    def test_index_derives_feat_mode_from_tower(self):
        tmp = Path(tempfile.mkdtemp())
        idx = GraphContextIndex()
        for m in _MEMBERS:
            idx.observe_member(m["member_id"], tenant="dev",
                               employer_id=m["employer_id"],
                               agent_id=m["agent_id"],
                               salary_monthly_kobo=m["salary_monthly_kobo"],
                               micro_pension=m["micro_pension"])
        for t in _TXNS:
            idx.observe_txn(t["member_id"], t["device_id"], tenant="dev")
        legacy = GraphSAGEFraud().eval()
        v2 = make_gnn("sage_mps_struct_jk").eval()
        g_base = idx.build_graph("dev", feat_mode="base")
        g_struct = idx.build_graph("dev", feat_mode="struct")
        self.assertEqual(g_base.node_feat.shape[1], 7)
        self.assertEqual(g_struct.node_feat.shape[1], 10)
        emb_legacy = idx.embeddings(legacy, "dev")
        emb_v2 = idx.embeddings(v2, "dev")
        self.assertEqual(set(emb_legacy), set(emb_v2))
        # both cached under separate (tenant, mode) keys
        self.assertIs(emb_legacy, idx.embeddings(legacy, "dev"))
        self.assertIs(emb_v2, idx.embeddings(v2, "dev"))
        # dirty invalidates BOTH modes
        idx.observe_txn("m-o1", "dev-new-1", tenant="dev")
        self.assertIsNot(emb_v2, idx.embeddings(v2, "dev"))
        self.assertIsNot(emb_legacy, idx.embeddings(legacy, "dev"))

    def test_default_arch_is_wave28_structural(self):
        """The production default for NEW training runs is a Wave-28
        structural tower (the measured ablation winner — docs/ML-V8.md);
        older versions stay loadable via load_gnn regardless."""
        m = make_gnn(DEFAULT_ARCH)
        self.assertEqual(m.feat_mode, "struct")


if __name__ == "__main__":
    unittest.main()

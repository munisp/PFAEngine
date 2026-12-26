"""Tests for the serving-time graph context (pfa_ml.graph_index) — the
Wave-26 change that lets /score compute REAL GNN neighbor features
instead of the documented cold-start zeros (docs/ML-A5-H9.md §5).

Covered:
  * ring device found (a device shared across members is linked and
    embedded),
  * cold-start honesty (a genuinely unseen member keeps the zero),
  * no cross-tenant leak (same device id in two tenants never joins),
  * incremental observation (the /score traffic path),
  * the /score integration (live vs cold vs override in the response).
"""
import json
import threading
import unittest
import urllib.request
from http.server import ThreadingHTTPServer
from pathlib import Path
import tempfile

import numpy as np
import torch

from pfa_ml import serve, synthgen
from pfa_ml.graph import FraudGraph
from pfa_ml.graph_index import GraphContextIndex
from pfa_ml.models.gnn import GraphSAGEFraud
from pfa_ml.train import load_samples


def _gnn(seed: int = 7) -> GraphSAGEFraud:
    torch.manual_seed(seed)
    gnn = GraphSAGEFraud()
    gnn.eval()
    return gnn


def _ring_index(tenant: str = "dev") -> GraphContextIndex:
    """Three members share one ring device; one member on its own."""
    idx = GraphContextIndex()
    for i, mid in enumerate(("m-a", "m-b", "m-c", "m-d")):
        idx.observe_member(mid, tenant=tenant,
                           employer_id=f"emp-{i % 2}",
                           agent_id=f"agt-{i % 2}",
                           salary_monthly_kobo=100_000 * (i + 1))
    for mid in ("m-a", "m-b", "m-c"):
        idx.observe_txn(mid, "dev-ring-0001", tenant=tenant)
    idx.observe_txn("m-d", "dev-own-9", tenant=tenant)
    return idx


class TestGraphContextIndex(unittest.TestCase):
    def test_ring_device_found(self):
        idx = _ring_index()
        self.assertEqual(idx.members_on_device("dev-ring-0001"),
                         {"m-a", "m-b", "m-c"})
        self.assertEqual(idx.device_sharing("dev-ring-0001"), 3)
        self.assertEqual(idx.devices_of("m-a"), {"dev-ring-0001"})
        g = idx.build_graph()
        di = g.ent_idx["dev-ring-0001"]
        # the ring device is connected to all three member nodes
        linked = {b for a, b in g.edges if a == di}
        self.assertEqual(linked, {g.member_idx[m]
                                  for m in ("m-a", "m-b", "m-c")})

    def test_cold_start_zero_then_live(self):
        idx = _ring_index()
        gnn = _gnn()
        emb, cold = idx.member_embedding("m-never-seen", gnn)
        self.assertTrue(cold)
        np.testing.assert_array_equal(emb, np.zeros(32, np.float32))
        # an EXISTING member produces a real embedding from the graph
        live_emb, cold = idx.member_embedding("m-a", gnn)
        self.assertFalse(cold)
        self.assertEqual(live_emb.shape, (32,))
        self.assertGreater(float(np.abs(live_emb).sum()), 0.0)
        # cold start is honest until the member is observed; afterwards
        # the same member is live (the /score observe path).
        self.assertFalse(idx.known_member("m-new"))
        idx.observe_txn("m-new", "dev-x")
        self.assertTrue(idx.known_member("m-new"))
        emb2, cold2 = idx.member_embedding("m-new", gnn)
        self.assertFalse(cold2)

    def test_ring_members_share_neighbourhood(self):
        # ring members embed off shared structure: their embeddings are
        # closer to each other than to the isolated own-device member.
        idx = _ring_index()
        gnn = _gnn()
        emb = idx.embeddings(gnn)
        a, b, d = emb["m-a"], emb["m-b"], emb["m-d"]
        self.assertLess(float(np.linalg.norm(a - b)),
                        float(np.linalg.norm(a - d)))

    def test_no_cross_tenant_leak(self):
        idx = GraphContextIndex()
        idx.observe_txn("m-a", "dev-shared", tenant="tenant-a")
        idx.observe_txn("m-b", "dev-shared", tenant="tenant-a")
        idx.observe_txn("m-z", "dev-shared", tenant="tenant-b")
        # same raw device id, disjoint tenant views
        self.assertEqual(idx.members_on_device("dev-shared",
                                               tenant="tenant-a"),
                         {"m-a", "m-b"})
        self.assertEqual(idx.members_on_device("dev-shared",
                                               tenant="tenant-b"),
                         {"m-z"})
        self.assertEqual(idx.device_sharing("dev-shared",
                                            tenant="tenant-a"), 2)
        self.assertEqual(idx.device_sharing("dev-shared",
                                            tenant="tenant-b"), 1)
        ga = idx.build_graph("tenant-a")
        self.assertNotIn("m-z", ga.member_idx)
        self.assertNotIn("dev-shared",
                         idx.build_graph("tenant-b").member_idx)
        # embeddings are tenant-scoped too
        emb_a = idx.embeddings(_gnn(), "tenant-a")
        self.assertEqual(set(emb_a), {"m-a", "m-b"})
        self.assertTrue(idx.known_device("dev-shared",
                                         tenant="tenant-b"))
        self.assertFalse(idx.known_member("m-z", tenant="tenant-a"))

    def test_observe_idempotent_and_cache_invalidation(self):
        idx = GraphContextIndex()
        self.assertTrue(idx.observe_txn("m-a", "dev-1"))
        self.assertFalse(idx.observe_txn("m-a", "dev-1"))  # known edge
        gnn = _gnn()
        first = idx.embeddings(gnn)
        self.assertEqual(set(first), {"m-a"})
        idx.observe_txn("m-b", "dev-1")
        second = idx.embeddings(gnn)
        self.assertEqual(set(second), {"m-a", "m-b"})
        # cached: no change -> identical object
        self.assertIs(second, idx.embeddings(gnn))

    def test_from_data_dir_matches_training_graph(self):
        """The serving index built from the same window reproduces the
        training graph's device<->member structure."""
        with tempfile.TemporaryDirectory() as tmp:
            g = synthgen.Generator(seed=11, n_members=60, n_months=3)
            g.run(Path(tmp))
            _, txns, _ = load_samples(Path(tmp))
            idx = GraphContextIndex.from_data_dir(tmp)
            fg = FraudGraph.build(tmp)
            self.assertEqual(len(idx.members), len(fg.member_idx))
            want: dict[str, set] = {}
            for t in txns:
                want.setdefault(t["device_id"], set()).add(t["member_id"])
            rings = {d for d in want if d.startswith("dev-ring-")}
            self.assertTrue(rings)  # dataset really has ring devices
            for d in rings:
                self.assertEqual(idx.members_on_device(d), want[d])
            for t in txns[:50]:
                self.assertIn(t["device_id"],
                              idx.devices_of(t["member_id"]))

    def test_from_data_dir_pg_parquet_no_device_column(self):
        """PG mode: the contribution extract (pfa_ml.extract) carries no
        device_id — members load, device edges stay empty (honest)."""
        import pyarrow as pa
        import pyarrow.parquet as pq
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            pq.write_table(pa.table({
                "member_id": ["m-1", "m-2"], "rsa_pin": ["p1", "p2"],
                "fund_id": ["f1", "f1"], "status": ["active"] * 2}),
                tmp / "members.parquet")
            pq.write_table(pa.table({
                "txn_id": ["t1"], "member_id": ["m-1"],
                "kind": ["contribution"], "amount_kobo": [1000],
                "channel": [None], "state": [None], "ts": [1]}),
                tmp / "transactions.parquet")
            idx = GraphContextIndex.from_data_dir(tmp)
            self.assertTrue(idx.known_member("m-1"))
            self.assertTrue(idx.known_member("m-2"))
            self.assertEqual(idx.device_members, {})


class _EmbModel:
    """Champion stand-in: score reflects the GNN embedding so the test
    can tell a live embedding from the cold zero."""

    def __init__(self):
        self.seen = []

    def score(self, tab, seq, emb):
        self.seen.append(float(np.asarray(emb, dtype=np.float64).sum()))
        return 0.5


def _post(port, body: dict):
    req = urllib.request.Request(f"http://127.0.0.1:{port}/score",
                                 data=json.dumps(body).encode(),
                                 method="POST")
    req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=5) as resp:
        return json.loads(resp.read().decode())


TXN = {"txn_id": "t1", "member_id": "m-a", "kind": "withdrawal",
       "amount_kobo": 5000, "channel": "web", "state": "LA",
       "day": 100, "minute_of_day": 600, "device_id": "dev-ring-0001"}


class TestServeGraphContext(unittest.TestCase):
    """End-to-end through the real serve.Handler."""

    @classmethod
    def setUpClass(cls):
        with serve._lock:
            cls._saved_state = dict(serve._state)
        cls._saved_index = serve._graph_index
        cls.model = _EmbModel()
        serve._state.update(model=cls.model, threshold=0.5,
                            version="fraudfusion:v9", meta={}, gnn=_gnn())
        serve._graph_index = _ring_index()
        cls.srv = ThreadingHTTPServer(("127.0.0.1", 0), serve.Handler)
        cls.port = cls.srv.server_address[1]
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()
        cls.srv.server_close()
        with serve._lock:
            serve._state.update(cls._saved_state)
        serve._graph_index = cls._saved_index

    def test_known_member_live_unknown_cold(self):
        r = _post(self.port, {"member_id": "m-a", "txn": dict(TXN),
                              "history": []})
        self.assertEqual(r["gnn"], "live")
        live_sum = self.model.seen[-1]
        self.assertNotAlmostEqual(live_sum, 0.0)
        txn2 = dict(TXN, member_id="m-stranger", device_id="dev-new")
        r = _post(self.port, {"member_id": "m-stranger", "txn": txn2,
                              "history": []})
        self.assertEqual(r["gnn"], "cold")
        self.assertAlmostEqual(self.model.seen[-1], 0.0)
        # after observation the same member is live on the next score
        r = _post(self.port, {"member_id": "m-stranger", "txn": txn2,
                              "history": []})
        self.assertEqual(r["gnn"], "live")

    def test_explicit_override_wins(self):
        r = _post(self.port, {"member_id": "m-a", "txn": dict(TXN),
                              "history": [],
                              "gnn_embedding": [0.0] * 32})
        self.assertEqual(r["gnn"], "override")
        self.assertAlmostEqual(self.model.seen[-1], 0.0)


if __name__ == "__main__":
    unittest.main()

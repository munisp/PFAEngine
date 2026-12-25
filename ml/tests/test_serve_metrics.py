"""Tests for the /metrics Prometheus endpoint on the ml-serve service.

Spins the real serve.Handler up on an ephemeral loopback port (dev mode,
no token), scores a few synthetic transactions, and asserts the
exposition format carries counters, the latency histogram, the champion
version gauge, the drift PSI gauge and the A/B split gauges.
"""
import json
import re
import threading
import unittest
import urllib.request
from http.server import ThreadingHTTPServer

import numpy as np

from pfa_ml import serve


def _req(port, method, path, data=None):
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}",
                                 data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=5) as resp:
        return resp.status, resp.read().decode()


class FakeModel:
    """Stand-in champion: deterministic sigmoid-ish score."""

    def score(self, tab, seq, emb):
        return float(1.0 / (1.0 + np.exp(-(tab[0] * 12 - 8))))


TXN = {"txn_id": "t1", "member_id": "m-1", "kind": "withdrawal",
       "amount_kobo": 5_000_000_00, "channel": "ussd", "state": "LA",
       "day": 100, "minute_of_day": 600, "device_id": "d1"}


class TestServeMetrics(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        with serve._lock:
            cls._saved_state = dict(serve._state)
        serve._state.update(model=FakeModel(), threshold=0.5,
                            version="fraudfusion:v9", meta={})
        cls.srv = ThreadingHTTPServer(("127.0.0.1", 0), serve.Handler)
        cls.port = cls.srv.server_address[1]
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()
        cls.srv.server_close()
        with serve._lock:
            serve._state.update(cls._saved_state)

    def _score(self, i):
        txn = dict(TXN, txn_id=f"t{i}", amount_kobo=TXN["amount_kobo"] + i)
        body = json.dumps({"member_id": f"m-{i % 7}", "txn": txn,
                           "history": []}).encode()
        code, text = _req(self.port, "POST", "/score", body)
        self.assertEqual(code, 200)
        return json.loads(text)

    def test_metrics_endpoint_public_and_complete(self):
        for i in range(5):
            self._score(i)
        code, text = _req(self.port, "GET", "/metrics")
        self.assertEqual(code, 200)
        # counters present and non-zero (fake model scores above threshold)
        total = re.search(r'pfa_ml_score_total\{result="flagged"\} (\d+)',
                          text)
        self.assertIsNotNone(total, text)
        self.assertGreaterEqual(int(total.group(1)), 1)
        self.assertIn('pfa_ml_score_total{result="ok"}', text)
        self.assertIn('pfa_ml_score_total{result="degraded"}', text)
        # histogram series complete
        self.assertIn("pfa_ml_score_latency_seconds_bucket{le=\"+Inf\"}",
                      text)
        self.assertIn("pfa_ml_score_latency_seconds_sum", text)
        count = re.search(r"pfa_ml_score_latency_seconds_count (\d+)", text)
        self.assertGreaterEqual(int(count.group(1)), 1)
        # champion version gauge reflects the loaded champion
        self.assertIn('pfa_ml_champion_version{version="fraudfusion:v9"} 1',
                      text)
        # drift + ab gauges exist
        self.assertRegex(text, r"pfa_ml_drift_psi [\d.]+")
        self.assertRegex(text, r'pfa_ml_ab_split\{variant="champion"\} \d+')
        self.assertRegex(text,
                         r'pfa_ml_ab_split\{variant="challenger"\} \d+')

    def test_degraded_counted_when_no_model(self):
        with serve._lock:
            saved = dict(serve._state)
        serve._state.update(model=None, version=None)
        try:
            body = json.dumps({"member_id": "m", "txn": {}}).encode()
            code, text = _req(self.port, "POST", "/score", body)
            self.assertEqual(code, 200)
            self.assertTrue(json.loads(text)["degraded"])
            code, m = _req(self.port, "GET", "/metrics")
            self.assertIn('pfa_ml_score_total{result="degraded"}', m)
            self.assertIn('pfa_ml_champion_version{version="none"} 0', m)
        finally:
            with serve._lock:
                serve._state.update(saved)

    def test_drift_psi_recomputes_on_window(self):
        # Feed enough rows to build the reference window and confirm the
        # internal gauge updater produces a finite PSI.
        serve._feat_window.clear()
        serve._feat_reference = None
        rng = np.random.RandomState(0)
        for i in range(260):
            tab = np.zeros(20, dtype=np.float32)
            tab[0] = rng.normal(0.5, 0.01)
            serve._observe_features(tab)
        self.assertIsNotNone(serve._feat_reference)
        # shift the mean strongly -> PSI gauge should move off zero
        for i in range(250):
            tab = np.zeros(20, dtype=np.float32)
            tab[0] = rng.normal(2.5, 0.01)
            serve._observe_features(tab)
        self.assertGreater(serve._metrics["drift_psi"], 0.0)
        serve._feat_window.clear()
        serve._feat_reference = None


if __name__ == "__main__":
    unittest.main()

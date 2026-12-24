"""Bearer-token auth tests for the ml-serve inference service (Wave 3).

Spins the real serve.Handler up on an ephemeral loopback port with no
champion model registered (degraded mode is enough for the auth matrix)
and asserts /healthz stays public while /score, /reload and /registry
require the token.

Run: python -m unittest ml.tests.test_serve_auth -v   (from repo root,
     PYTHONPATH=<site-packages>:ml)
"""
import json
import os
import threading
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

from pfa_ml import serve

TOKEN = "test-ml-token"


def _req(port, method, path, token=None, data=None):
    body = data if data is not None else (b"{}" if method == "POST" else None)
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}",
                                 data=body, method=method)
    if body is not None:
        req.add_header("Content-Type", "application/json")
    if token is not None:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status, json.loads(resp.read())
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read())


class ServeAuthTestBase(unittest.TestCase):
    def setUp(self):
        self._saved = {k: os.environ.get(k) for k in
                       ("ML_SERVICE_TOKEN", "ML_AUTH_REQUIRED", "ENV")}
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), serve.Handler)
        self.port = self.srv.server_address[1]
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()
        for k, v in self._saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v


class TestServeBearerAuth(ServeAuthTestBase):
    def setUp(self):
        super().setUp()
        os.environ["ML_SERVICE_TOKEN"] = TOKEN
        os.environ.pop("ML_AUTH_REQUIRED", None)
        os.environ.pop("ENV", None)

    def test_healthz_is_public(self):
        code, body = _req(self.port, "GET", "/healthz")
        self.assertEqual(code, 200)
        self.assertEqual(body["status"], "ok")

    def test_401_score_no_token(self):
        code, body = _req(self.port, "POST", "/score",
                          data=b'{"member_id": "m", "txn": {}}')
        self.assertEqual(code, 401)
        self.assertIn("unauthorized", body["error"])

    def test_401_score_wrong_token(self):
        code, _ = _req(self.port, "POST", "/score", token="nope",
                       data=b'{"member_id": "m", "txn": {}}')
        self.assertEqual(code, 401)

    def test_401_reload_no_token(self):
        code, _ = _req(self.port, "POST", "/reload")
        self.assertEqual(code, 401)

    def test_401_registry_no_token(self):
        code, _ = _req(self.port, "GET", "/registry")
        self.assertEqual(code, 401)

    def test_200_score_right_token_degraded(self):
        # No champion loaded → degraded 200 (auth passed; fail-closed body).
        code, body = _req(self.port, "POST", "/score", token=TOKEN,
                          data=b'{"member_id": "m", "txn": {}}')
        self.assertEqual(code, 200)
        self.assertTrue(body["degraded"])


class TestServeDevMode(ServeAuthTestBase):
    def setUp(self):
        super().setUp()
        for k in ("ML_SERVICE_TOKEN", "ML_AUTH_REQUIRED", "ENV"):
            os.environ.pop(k, None)

    def test_dev_mode_allows_unauthenticated(self):
        code, body = _req(self.port, "POST", "/score",
                          data=b'{"member_id": "m", "txn": {}}')
        self.assertEqual(code, 200)
        self.assertTrue(body["degraded"])


class TestServeStartupGate(unittest.TestCase):
    def setUp(self):
        self._saved = {k: os.environ.get(k) for k in
                       ("ML_SERVICE_TOKEN", "ML_AUTH_REQUIRED", "ENV")}

    def tearDown(self):
        for k, v in self._saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def test_refuses_in_production_without_token(self):
        os.environ.pop("ML_SERVICE_TOKEN", None)
        os.environ["ENV"] = "production"
        with self.assertRaises(SystemExit):
            serve._auth_or_exit()

    def test_refuses_when_auth_required(self):
        os.environ.pop("ML_SERVICE_TOKEN", None)
        os.environ.pop("ENV", None)
        os.environ["ML_AUTH_REQUIRED"] = "true"
        with self.assertRaises(SystemExit):
            serve._auth_or_exit()

    def test_dev_mode_starts(self):
        for k in ("ML_SERVICE_TOKEN", "ML_AUTH_REQUIRED", "ENV"):
            os.environ.pop(k, None)
        serve._auth_or_exit()  # must not raise


if __name__ == "__main__":
    unittest.main()

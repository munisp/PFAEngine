"""Bearer-token auth tests for the kyc-service sidecar (Wave 3, NDPA).

Spins the real Handler up on an ephemeral loopback port and asserts the
401/200 matrix plus the fail-closed startup gate. Heavy models are never
loaded — the extract handler is stubbed.

Run: python -m unittest discover -s ml/kyc_service/tests -v
"""
import json
import os
import sys
import threading
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import app  # noqa: E402

TOKEN = "test-sidecar-token"


def _post(port, path, token=None):
    req = urllib.request.Request(
        f"http://127.0.0.1:{port}{path}",
        data=b'{"image_b64": "eA=="}', method="POST",
        headers={"Content-Type": "application/json"})
    if token is not None:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status, json.loads(resp.read())
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read())


def _get(port, path, token=None):
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}")
    if token is not None:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status, json.loads(resp.read())
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read())


class AuthTestBase(unittest.TestCase):
    def setUp(self):
        self._saved = {k: os.environ.get(k) for k in
                       ("KYC_SERVICE_TOKEN", "KYC_AUTH_REQUIRED", "ENV")}
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), app.Handler)
        self.port = self.srv.server_address[1]
        self.thread = threading.Thread(target=self.srv.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()
        for k, v in self._saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v


class TestBearerAuth(AuthTestBase):
    def setUp(self):
        super().setUp()
        os.environ["KYC_SERVICE_TOKEN"] = TOKEN
        os.environ.pop("KYC_AUTH_REQUIRED", None)
        os.environ.pop("ENV", None)
        self._orig_extract = app.do_extract
        app.do_extract = lambda image_b64, doc_type: {"fields": {}, "confidence": 0.9}

    def tearDown(self):
        app.do_extract = self._orig_extract
        super().tearDown()

    def test_healthz_is_public(self):
        code, body = _get(self.port, "/healthz")
        self.assertEqual(code, 200)
        self.assertTrue(body["ok"])

    def test_401_no_token(self):
        code, body = _post(self.port, "/extract")
        self.assertEqual(code, 401)
        self.assertFalse(body["ok"])
        self.assertIn("unauthorized", body["error"])

    def test_401_wrong_token(self):
        code, body = _post(self.port, "/extract", token="nope")
        self.assertEqual(code, 401)
        self.assertFalse(body["ok"])

    def test_401_malformed_scheme(self):
        req = urllib.request.Request(
            f"http://127.0.0.1:{self.port}/extract", data=b"{}", method="POST",
            headers={"Authorization": f"Basic {TOKEN}"})
        with self.assertRaises(urllib.error.HTTPError) as ctx:
            urllib.request.urlopen(req, timeout=5)
        self.assertEqual(ctx.exception.code, 401)

    def test_200_right_token(self):
        code, body = _post(self.port, "/extract", token=TOKEN)
        self.assertEqual(code, 200)
        self.assertTrue(body["ok"])
        self.assertEqual(body["fields"], {})

    def test_get_routes_also_gated(self):
        code, _ = _get(self.port, "/anything-else")
        self.assertEqual(code, 401)
        code, body = _get(self.port, "/anything-else", token=TOKEN)
        self.assertEqual(code, 404)
        self.assertFalse(body["ok"])


class TestDevModeOpen(AuthTestBase):
    def setUp(self):
        super().setUp()
        for k in ("KYC_SERVICE_TOKEN", "KYC_AUTH_REQUIRED", "ENV"):
            os.environ.pop(k, None)

    def test_dev_mode_allows_unauthenticated(self):
        orig = app.do_extract
        app.do_extract = lambda image_b64, doc_type: {"fields": {}}
        try:
            code, body = _post(self.port, "/extract")
        finally:
            app.do_extract = orig
        self.assertEqual(code, 200)
        self.assertTrue(body["ok"])

    def test_dev_mode_healthz_public(self):
        code, body = _get(self.port, "/healthz")
        self.assertEqual(code, 200)
        self.assertTrue(body["ok"])


class TestStartupGate(unittest.TestCase):
    def setUp(self):
        self._saved = {k: os.environ.get(k) for k in
                       ("KYC_SERVICE_TOKEN", "KYC_AUTH_REQUIRED", "ENV")}

    def tearDown(self):
        for k, v in self._saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def test_refuses_to_start_in_production_without_token(self):
        os.environ.pop("KYC_SERVICE_TOKEN", None)
        os.environ["ENV"] = "production"
        with self.assertRaises(SystemExit):
            app._auth_or_exit()

    def test_refuses_to_start_when_auth_required(self):
        os.environ.pop("KYC_SERVICE_TOKEN", None)
        os.environ.pop("ENV", None)
        os.environ["KYC_AUTH_REQUIRED"] = "true"
        with self.assertRaises(SystemExit):
            app._auth_or_exit()

    def test_dev_mode_starts_with_warning(self):
        for k in ("KYC_SERVICE_TOKEN", "KYC_AUTH_REQUIRED", "ENV"):
            os.environ.pop(k, None)
        app._auth_or_exit()  # must not raise

    def test_token_set_starts(self):
        os.environ["KYC_SERVICE_TOKEN"] = TOKEN
        os.environ["ENV"] = "production"
        app._auth_or_exit()  # token present: production is fine


if __name__ == "__main__":
    unittest.main()

"""S3 write-through mirror tests (docs/ANALYTICS.md gap #6).

No real S3 calls in unit tests: the client's HTTP transport is injected
(a fake opener), plus one LIVE smoke test against an in-process
path-style fake S3 (http.server on localhost — still no external
service).

    python3 -m unittest discover analytics        # from repo root
    (test_lakes3.py is the discovery shim for this file)
"""
from __future__ import annotations

import hashlib
import hmac as hmac_mod
import json
import re
import shutil
import sys
import tempfile
import threading
import unittest
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import lakeio  # noqa: E402
import lakes3  # noqa: E402

CFG = lakes3.Config(endpoint="minio.test:9000", bucket="pfa-lake",
                    access_key="AKID", secret_key="SECRET",
                    region="us-east-1", use_ssl=False, prefix="lake")

NOW = datetime(2024, 6, 1, 12, 0, 0, tzinfo=timezone.utc)


class FakeTransport:
    """In-memory object store with the client's opener signature."""

    def __init__(self):
        self.objects: dict[str, bytes] = {}
        self.calls: list[dict] = []
        self.fail_with: Exception | None = None

    def __call__(self, method, url, headers, body):
        self.calls.append({"method": method, "url": url,
                           "headers": dict(headers), "body": body})
        if self.fail_with is not None:
            raise self.fail_with
        u = urlsplit(url)
        # Real S3 stores the URL-DECODED path as the object key (the
        # client percent-encodes, e.g. hive '=' -> %3D, like blobstore).
        from urllib.parse import unquote
        key = unquote(u.path).split("/", 2)[2] if u.path.count("/") >= 2 else ""
        if method == "PUT":
            self.objects[key] = body
            return 200, {}, b""
        if method == "DELETE":
            self.objects.pop(key, None)
            return 204, {}, b""
        if method == "GET" and "list-type=2" in u.query:
            from urllib.parse import parse_qs
            prefix = parse_qs(u.query).get("prefix", [""])[0]
            keys = "".join(f"<Key>{k}</Key>" for k in sorted(self.objects)
                           if k.startswith(prefix))
            return 200, {}, f"<ListBucketResult>{keys}</ListBucketResult>".encode()
        if method == "GET":
            if key not in self.objects:
                return 404, {}, b"<Error><Code>NoSuchKey</Code></Error>"
            return 200, {}, self.objects[key]
        return 400, {}, b""


def make_lake(root: Path, transport: FakeTransport,
              required: bool | None = None) -> lakes3.S3MirrorLake:
    cfg = lakes3.Config(endpoint=CFG.endpoint, bucket=CFG.bucket,
                        access_key=CFG.access_key, secret_key=CFG.secret_key,
                        region=CFG.region, use_ssl=False, prefix="lake",
                        required=CFG.required if required is None else required)
    client = lakes3.S3Client(cfg, opener=transport, now=lambda: NOW)
    return lakes3.S3MirrorLake(root, client)


class TestConfig(unittest.TestCase):
    def test_unset_means_filesystem_fallback(self):
        self.assertIsNone(lakes3.config_from_env({}))
        lio = lakes3.from_env(Path("/tmp/x"), {})
        self.assertIs(type(lio), lakeio.LocalLake)

    def test_partial_config_is_fail_closed(self):
        env = {"LAKE_S3_BUCKET": "b", "LAKE_S3_ENDPOINT": "h:9000"}
        with self.assertRaises(RuntimeError) as ctx:
            lakes3.config_from_env(env)
        msg = str(ctx.exception)
        self.assertIn("LAKE_S3_ACCESS_KEY", msg)
        self.assertIn("LAKE_S3_SECRET_KEY", msg)
        self.assertNotIn("LAKE_S3_BUCKET", msg)

    def test_full_config_defaults(self):
        env = {"LAKE_S3_BUCKET": "b", "LAKE_S3_ENDPOINT": "http://h:9000",
               "LAKE_S3_ACCESS_KEY": "a", "LAKE_S3_SECRET_KEY": "s"}
        cfg = lakes3.config_from_env(env)
        self.assertEqual(cfg.endpoint, "h:9000")  # scheme stripped
        self.assertEqual(cfg.region, "us-east-1")
        self.assertTrue(cfg.use_ssl)
        self.assertFalse(cfg.required)


class TestMirrorSemantics(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="lakes3-test-"))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.transport = FakeTransport()
        self.lake = make_lake(self.tmp, self.transport)

    def test_write_through_put_get(self):
        self.lake.write_bytes("bronze/member/dt=2024-06-01/part.parquet",
                              b"PAR1-data")
        # Local copy is the read path.
        self.assertEqual(
            (self.tmp / "bronze/member/dt=2024-06-01/part.parquet")
            .read_bytes(), b"PAR1-data")
        self.assertEqual(self.lake.read_bytes(
            "bronze/member/dt=2024-06-01/part.parquet"), b"PAR1-data")
        # Mirrored under the configured prefix, path-style URL.
        self.assertEqual(self.transport.objects.get(
            "lake/bronze/member/dt=2024-06-01/part.parquet"), b"PAR1-data")
        put = next(c for c in self.transport.calls if c["method"] == "PUT")
        self.assertTrue(put["url"].startswith(
            "http://minio.test:9000/pfa-lake/lake/bronze/"))
        # Atomic semantics mirrored: the final object went up as ONE PUT
        # and any stale .tmp object was cleaned up.
        self.assertFalse(any(k.endswith(".tmp") for k in self.transport.objects))
        self.assertTrue(any(c["method"] == "DELETE" and c["url"].endswith(".tmp")
                            for c in self.transport.calls))
        self.assertFalse((self.tmp / "bronze/member/dt=2024-06-01/part.parquet.tmp").exists())

    def test_sigv4_headers(self):
        self.lake.write_bytes("a/b.bin", b"payload")
        put = next(c for c in self.transport.calls if c["method"] == "PUT")
        h = put["headers"]
        self.assertEqual(h["X-Amz-Content-Sha256"],
                         hashlib.sha256(b"payload").hexdigest())
        self.assertEqual(h["X-Amz-Date"], "20240601T120000Z")
        auth = h["Authorization"]
        m = re.match(r"AWS4-HMAC-SHA256 Credential=AKID/(\d{8})/us-east-1/"
                     r"s3/aws4_request, SignedHeaders=host;x-amz-content-"
                     r"sha256;x-amz-date, Signature=([0-9a-f]{64})", auth)
        self.assertIsNotNone(m, auth)
        # Independently recompute the expected signature (known-answer
        # check, not a tautology: this block is the reference algorithm).
        payload_hash = hashlib.sha256(b"payload").hexdigest()
        canonical = "\n".join([
            "PUT", "/pfa-lake/lake/a/b.bin", "",
            f"host:minio.test:9000\n"
            f"x-amz-content-sha256:{payload_hash}\n"
            f"x-amz-date:20240601T120000Z\n",
            "host;x-amz-content-sha256;x-amz-date", payload_hash])
        sts = "\n".join([
            "AWS4-HMAC-SHA256", "20240601T120000Z",
            "20240601/us-east-1/s3/aws4_request",
            hashlib.sha256(canonical.encode()).hexdigest()])

        def hm(key, data):
            return hmac_mod.new(key, data.encode(), hashlib.sha256).digest()

        k = hm(b"AWS4SECRET", "20240601")
        k = hm(k, "us-east-1")
        k = hm(k, "s3")
        k = hm(k, "aws4_request")
        expected = hmac_mod.new(k, sts.encode(), hashlib.sha256).hexdigest()
        self.assertEqual(m.group(2), expected)

    def test_replace_delete_remove_dir_mirrored(self):
        self.lake.write_bytes("d/f1", b"one")
        self.transport.calls.clear()
        self.lake.replace("d/f1", "d/f2")
        self.assertEqual(self.transport.objects.get("lake/d/f2"), b"one")
        self.assertNotIn("lake/d/f1", self.transport.objects)
        self.assertEqual(self.lake.read_bytes("d/f2"), b"one")

        self.lake.write_bytes("d/sub/f3", b"three")
        self.transport.calls.clear()
        self.lake.remove_dir("d")
        keys = [k for k in self.transport.objects if k.startswith("lake/d/")]
        self.assertEqual(keys, [])
        self.assertFalse((self.tmp / "d").exists())

    def test_fail_soft_by_default(self):
        self.transport.fail_with = OSError("minio unreachable")
        # Local write still lands; no exception escapes.
        self.lake.write_bytes("x/y", b"data")
        self.assertEqual((self.tmp / "x/y").read_bytes(), b"data")

    def test_fail_closed_when_required(self):
        lake = make_lake(self.tmp, self.transport, required=True)
        self.transport.fail_with = OSError("minio unreachable")
        with self.assertRaises(RuntimeError) as ctx:
            lake.write_bytes("x/y", b"data")
        self.assertIn("LAKE_S3_REQUIRED", str(ctx.exception))


class FakeS3Handler(BaseHTTPRequestHandler):
    """Path-style fake S3 over real HTTP (the live smoke target)."""

    store: dict = {}

    def _key(self):
        from urllib.parse import unquote
        parts = unquote(self.path.split("?", 1)[0]).split("/", 2)
        return parts[2] if len(parts) > 2 else ""

    def _out(self, code, body=b""):
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_PUT(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        type(self).store[self._key()] = body
        self._out(200)

    def do_DELETE(self):
        type(self).store.pop(self._key(), None)
        self._out(204)

    def do_GET(self):
        if "list-type=2" in self.path:
            from urllib.parse import parse_qs, urlsplit, unquote
            q = parse_qs(urlsplit(self.path).query)
            prefix = q.get("prefix", [""])[0]
            keys = "".join(f"<Key>{k}</Key>" for k in sorted(type(self).store)
                           if k.startswith(prefix))
            self._out(200, f"<ListBucketResult>{keys}</ListBucketResult>".encode())
            return
        key = self._key()
        if key not in type(self).store:
            self._out(404, b"<Error><Code>NoSuchKey</Code></Error>")
            return
        self._out(200, type(self).store[key])

    def log_message(self, *args):  # keep test output clean
        pass


class TestLiveSmokeLocalFake(unittest.TestCase):
    """Live smoke against a local path-style fake only (no real S3)."""

    def test_end_to_end_over_http(self):
        FakeS3Handler.store = {}
        srv = ThreadingHTTPServer(("127.0.0.1", 0), FakeS3Handler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.shutdown)
        host, port = srv.server_address
        env = {"LAKE_S3_BUCKET": "smoke", "LAKE_S3_ENDPOINT": f"{host}:{port}",
               "LAKE_S3_ACCESS_KEY": "k", "LAKE_S3_SECRET_KEY": "s",
               "LAKE_S3_USE_SSL": "false", "LAKE_S3_REQUIRED": "true"}
        tmp = Path(tempfile.mkdtemp(prefix="lakes3-smoke-"))
        self.addCleanup(shutil.rmtree, tmp, True)
        lake = lakes3.from_env(tmp, env)
        self.assertIsInstance(lake, lakes3.S3MirrorLake)
        lake.write_text("bronze/_manifest.json", json.dumps({"ok": True}))
        self.assertIn("bronze/_manifest.json", FakeS3Handler.store)
        # Local read path unchanged.
        self.assertEqual(json.loads(lake.read_text("bronze/_manifest.json")),
                         {"ok": True})


if __name__ == "__main__":  # pragma: no cover
    unittest.main()

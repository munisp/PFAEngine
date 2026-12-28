"""HTTP-level tests for the voice advisor sidecar (stdlib only)."""

import json
import os
import threading
import unittest
import urllib.request
import urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import server


def _post(url: str, payload: dict) -> tuple[int, dict]:
    req = urllib.request.Request(
        url, data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json"}, method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status, json.loads(resp.read().decode())
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read().decode())


class FakeWhisperHandler(BaseHTTPRequestHandler):
    """Minimal Whisper-compatible provider stub."""

    def log_message(self, fmt, *args):
        pass

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(length).decode())
        self.assert_hint = body.get("hint_lang")
        out = json.dumps({"text": "wetin dey my account", "confidence": 0.88}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)


class ServerTestBase(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.srv = server.make_server(port=0)
        cls.port = cls.srv.server_address[1]
        cls.thread = threading.Thread(target=cls.srv.serve_forever, daemon=True)
        cls.thread.start()
        cls.url = f"http://127.0.0.1:{cls.port}"

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()
        cls.srv.server_close()


class TestAdviseEndpoint(ServerTestBase):
    def test_advise_english(self):
        status, body = _post(self.url + "/advise", {"text": "what is my balance"})
        self.assertEqual(status, 200)
        self.assertEqual(body["intent"], "balance_inquiry")
        self.assertEqual(body["lang"], "en")
        self.assertEqual(body["reply_template_key"], "balance_inquiry.en")

    def test_advise_pidgin(self):
        status, body = _post(self.url + "/advise", {"text": "wetin dey my account"})
        self.assertEqual(status, 200)
        self.assertEqual(body["lang"], "pcm")

    def test_advise_lang_hint(self):
        status, body = _post(self.url + "/advise", {"text": "balance", "lang": "ig"})
        self.assertEqual(status, 200)
        self.assertEqual(body["lang"], "ig")

    def test_advise_empty_text_400(self):
        status, body = _post(self.url + "/advise", {"text": "  "})
        self.assertEqual(status, 400)
        self.assertEqual(body["error"]["code"], "BAD_REQUEST")

    def test_advise_works_without_whisper_url(self):
        # The whole point: /advise is fully local.
        self.assertFalse(os.environ.get("WHISPER_URL"))
        status, _ = _post(self.url + "/advise", {"text": "hello"})
        self.assertEqual(status, 200)


class TestTranscribeFailClosed(ServerTestBase):
    def test_unset_provider_503(self):
        old = os.environ.pop("WHISPER_URL", None)
        try:
            status, body = _post(self.url + "/transcribe", {"audio_b64": "QUJD"})
            self.assertEqual(status, 503)
            self.assertEqual(body["error"]["code"], "VOICE_PROVIDER_UNSET")
        finally:
            if old is not None:
                os.environ["WHISPER_URL"] = old

    def test_missing_audio_400(self):
        status, body = _post(self.url + "/transcribe", {})
        self.assertEqual(status, 400)


class TestTranscribeWithProvider(ServerTestBase):
    def test_provider_roundtrip(self):
        fake = ThreadingHTTPServer(("127.0.0.1", 0), FakeWhisperHandler)
        threading.Thread(target=fake.serve_forever, daemon=True).start()
        old = os.environ.get("WHISPER_URL")
        os.environ["WHISPER_URL"] = f"http://127.0.0.1:{fake.server_address[1]}/v1/transcribe"
        try:
            status, body = _post(
                self.url + "/transcribe", {"audio_b64": "QUJD", "hint_lang": "pcm"}
            )
            self.assertEqual(status, 200)
            self.assertEqual(body["text"], "wetin dey my account")
            # Provider sent no language: local heuristic detection fills it.
            self.assertEqual(body["lang"], "pcm")
            self.assertEqual(body["confidence"], 0.88)
        finally:
            if old is None:
                os.environ.pop("WHISPER_URL", None)
            else:
                os.environ["WHISPER_URL"] = old
            fake.shutdown()
            fake.server_close()

    def test_provider_unreachable_502(self):
        old = os.environ.get("WHISPER_URL")
        os.environ["WHISPER_URL"] = "http://127.0.0.1:1/nope"
        try:
            status, body = _post(self.url + "/transcribe", {"audio_b64": "QUJD"})
            self.assertEqual(status, 502)
            self.assertEqual(body["error"]["code"], "VOICE_PROVIDER_ERROR")
        finally:
            if old is None:
                os.environ.pop("WHISPER_URL", None)
            else:
                os.environ["WHISPER_URL"] = old


class TestHealthz(ServerTestBase):
    def test_healthz(self):
        with urllib.request.urlopen(self.url + "/healthz", timeout=5) as resp:
            body = json.loads(resp.read().decode())
        self.assertEqual(resp.status, 200)
        self.assertTrue(body["ok"])
        self.assertIn("whisper_configured", body)


if __name__ == "__main__":
    unittest.main()

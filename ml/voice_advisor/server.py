"""Stdlib-HTTP voice advisor sidecar (Wave 33 Track 1).

Endpoints:
  POST /transcribe  {audio_b64, hint_lang} -> {text, lang, confidence}
      Provider seam: env WHISPER_URL. FAIL-CLOSED: when WHISPER_URL is
      unset the endpoint returns 503 VOICE_PROVIDER_UNSET (the advisor
      text path keeps working without it). When set, the raw audio is
      forwarded to the provider as JSON and the provider's
      {text, language|lang, confidence} response is normalised; language
      is re-verified with the local heuristic detector.
  POST /advise      {text, lang?} -> {intent, slots, lang, reply_template_key}
      Fully local, deterministic (see nlu.py), served even when
      WHISPER_URL is unset.
  GET  /healthz     -> {"ok": true, "whisper_configured": bool}

Run:  python3 server.py  (env ADVISOR_PORT, default 8095)
Stdlib only — no pip dependencies.
"""

from __future__ import annotations

import json
import os
import urllib.request
import urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import nlu

MAX_BODY = 24 * 1024 * 1024  # ~24MB: voice payloads are base64 audio
PROVIDER_TIMEOUT = 15  # seconds


class ProviderUnset(Exception):
    """WHISPER_URL is not configured (fail-closed)."""


def transcribe(audio_b64: str, hint_lang: str | None = None) -> dict:
    """Forward audio to the configured Whisper-compatible provider.

    Raises ProviderUnset when WHISPER_URL is unset (fail-closed 503).
    """
    url = os.environ.get("WHISPER_URL", "").strip()
    if not url:
        raise ProviderUnset("WHISPER_URL is not configured")
    payload = json.dumps({"audio_b64": audio_b64, "hint_lang": hint_lang or ""}).encode()
    req = urllib.request.Request(
        url, data=payload, headers={"Content-Type": "application/json"}, method="POST"
    )
    with urllib.request.urlopen(req, timeout=PROVIDER_TIMEOUT) as resp:
        body = json.loads(resp.read().decode())
    text = str(body.get("text", "")).strip()
    lang = str(body.get("language") or body.get("lang") or "").strip()
    confidence = body.get("confidence")
    if lang not in nlu.LANGS:
        lang, det_conf = nlu.detect_language(text)
        if confidence is None:
            confidence = det_conf
    return {
        "text": text,
        "lang": lang,
        "confidence": float(confidence) if confidence is not None else None,
    }


def _error_body(code: str, message: str) -> bytes:
    return json.dumps({"error": {"code": code, "message": message}}).encode()


class Handler(BaseHTTPRequestHandler):
    server_version = "VoiceAdvisor/1.0"
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):  # keep logs quiet but available
        pass

    # -- helpers -----------------------------------------------------------
    def _read_json(self) -> dict | None:
        try:
            length = int(self.headers.get("Content-Length") or 0)
        except ValueError:
            length = 0
        if length <= 0 or length > MAX_BODY:
            self._send(400, _error_body("BAD_REQUEST", "missing or oversized JSON body"))
            return None
        try:
            return json.loads(self.rfile.read(length).decode())
        except (ValueError, UnicodeDecodeError):
            self._send(400, _error_body("BAD_JSON", "body is not valid JSON"))
            return None

    def _send(self, status: int, body: bytes) -> None:
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _send_json(self, status: int, obj: dict) -> None:
        self._send(status, json.dumps(obj).encode())

    # -- routing -----------------------------------------------------------
    def do_GET(self) -> None:
        if self.path == "/healthz":
            self._send_json(200, {
                "ok": True,
                "whisper_configured": bool(os.environ.get("WHISPER_URL", "").strip()),
            })
        else:
            self._send(404, _error_body("NOT_FOUND", "unknown path"))

    def do_POST(self) -> None:
        if self.path == "/advise":
            self._handle_advise()
        elif self.path == "/transcribe":
            self._handle_transcribe()
        else:
            self._send(404, _error_body("NOT_FOUND", "unknown path"))

    # -- handlers ----------------------------------------------------------
    def _handle_advise(self) -> None:
        body = self._read_json()
        if body is None:
            return
        text = str(body.get("text", ""))
        lang = body.get("lang")
        lang = str(lang) if isinstance(lang, str) and lang in nlu.LANGS else None
        if not text.strip():
            self._send(400, _error_body("BAD_REQUEST", "text is required"))
            return
        self._send_json(200, nlu.advise(text, lang))

    def _handle_transcribe(self) -> None:
        body = self._read_json()
        if body is None:
            return
        audio_b64 = str(body.get("audio_b64", ""))
        if not audio_b64.strip():
            self._send(400, _error_body("BAD_REQUEST", "audio_b64 is required"))
            return
        hint = body.get("hint_lang")
        hint = str(hint) if isinstance(hint, str) else None
        try:
            out = transcribe(audio_b64, hint)
        except ProviderUnset as exc:
            # FAIL-CLOSED: no speech provider configured.
            self._send(503, _error_body("VOICE_PROVIDER_UNSET", str(exc)))
            return
        except urllib.error.URLError as exc:
            self._send(502, _error_body("VOICE_PROVIDER_ERROR", f"provider unreachable: {exc.reason}"))
            return
        except Exception as exc:  # provider returned garbage
            self._send(502, _error_body("VOICE_PROVIDER_ERROR", str(exc)))
            return
        self._send_json(200, out)


def make_server(host: str = "127.0.0.1", port: int | None = None) -> ThreadingHTTPServer:
    if port is None:
        port = int(os.environ.get("ADVISOR_PORT", "8095"))
    return ThreadingHTTPServer((host, port), Handler)


if __name__ == "__main__":
    srv = make_server()
    print(f"voice_advisor listening on {srv.server_address}")
    srv.serve_forever()

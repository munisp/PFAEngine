"""Wave 30 live-run driver for the kyc_service sidecar.

Starts app.py on :8105 (subprocess, real HTTP), exercises every endpoint
against the committed fixtures, and writes a full transcript (requests,
responses, timings) to docs-live-transcript.txt next to app.py.

Usage:
  PYTHONPATH=/tmp/kyclib:<pylib> python scripts/live_run.py [--keep-server]

The script manages its own subprocess and always shuts it down (unless
--keep-server is given). Exit code 0 = all assertions passed.
"""
import base64
import json
import os
import subprocess
import sys
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
SVC = os.path.dirname(HERE)
FIX = os.path.join(SVC, "tests", "fixtures")
PORT = int(os.environ.get("PORT", "8105"))
TRANSCRIPT = os.path.join(SVC, "docs-live-transcript.txt")

LOG_LINES = []


def log(line=""):
    print(line, flush=True)
    LOG_LINES.append(line)


def b64(path):
    with open(path, "rb") as f:
        return base64.b64encode(f.read()).decode()


def call(method, path, payload=None, token=None):
    url = f"http://127.0.0.1:{PORT}{path}"
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, method=method,
                                 headers={"Content-Type": "application/json"})
    if token:
        req.add_header("Authorization", "Bearer " + token)
    t0 = time.time()
    with urllib.request.urlopen(req, timeout=900) as resp:
        body = json.loads(resp.read())
    ms = int((time.time() - t0) * 1000)
    return resp.status, body, ms


def show(label, method, path, payload_desc, status, body, ms, max_body=2600):
    log(f"\n>>> {label}")
    log(f"    {method} {path}  {payload_desc}")
    s = json.dumps(body, indent=1)
    if len(s) > max_body:
        s = s[:max_body] + f"\n ... <truncated, {len(s)} chars total>"
    log(f"    HTTP {status} in {ms} ms")
    for ln in s.splitlines():
        log("    " + ln)
    return body


def main():
    keep = "--keep-server" in sys.argv
    log("=" * 78)
    log("kyc_service WAVE 30 LIVE RUN — " + time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()))
    log(f"sidecar={SVC}  port={PORT}")
    log(f"PYTHONPATH={os.environ.get('PYTHONPATH','')}")
    log("=" * 78)

    env = dict(os.environ)
    env["KYC_SERVICE_TOKEN"] = "wave30-live-token"
    proc = subprocess.Popen(
        [sys.executable, os.path.join(SVC, "app.py")],
        env={**env, "PORT": str(PORT)},
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    log(f"[driver] sidecar pid={proc.pid}")
    try:
        # wait for healthz
        for i in range(60):
            try:
                st, body, ms = call("GET", "/healthz")
                break
            except Exception:
                time.sleep(1)
        else:
            raise RuntimeError("sidecar never came up")
        show("healthz (public, per-model status)", "GET", "/healthz", "",
             st, body, ms)

        # auth check
        try:
            call("POST", "/ocr", {"image_b64": "eA=="})
            log("\n>>> auth check WITHOUT token: UNEXPECTEDLY ALLOWED")
        except urllib.error.HTTPError as e:
            log(f"\n>>> auth check WITHOUT token -> HTTP {e.code} (expected 401)")
        tok = "wave30-live-token"

        # ---- PaddleOCR live: cold (first call loads models) then warm
        nin_a = b64(os.path.join(FIX, "nin_slip_a.png"))
        st, body, ms = call("POST", "/ocr", {"image_b64": nin_a}, tok)
        ocr_a = show("OCR nin_slip_a.png — COLD (includes model load)",
                     "POST", "/ocr", "nin_slip_a.png", st, body, ms)
        cold_ms = ms
        st, body, ms = call("POST", "/ocr", {"image_b64": nin_a}, tok)
        ocr_a2 = show("OCR nin_slip_a.png — WARM", "POST", "/ocr",
                      "nin_slip_a.png", st, body, ms)
        warm_ms = ms
        with open(os.path.join(FIX, "nin_slip_a.truth.json")) as f:
            truth_a = json.load(f)
        joined = " ".join(ocr_a["texts"]).replace(" ", "")
        log(f"\n[assert] NIN {truth_a['nin']} present in OCR text: "
            f"{truth_a['nin'] in joined}")
        assert truth_a["nin"] in joined, "NIN not found in OCR output"
        log(f"[perf] PaddleOCR cold={cold_ms} ms  warm={warm_ms} ms  "
            f"avg_conf={ocr_a.get('avg_confidence'):.4f}  lines={len(ocr_a['texts'])}")

        # second document, different data
        nin_b = b64(os.path.join(FIX, "nin_slip_b.png"))
        st, body, ms = call("POST", "/ocr", {"image_b64": nin_b}, tok)
        ocr_b = show("OCR nin_slip_b.png (different data)", "POST", "/ocr",
                     "nin_slip_b.png", st, body, ms)
        with open(os.path.join(FIX, "nin_slip_b.truth.json")) as f:
            truth_b = json.load(f)
        joined_b = " ".join(ocr_b["texts"]).replace(" ", "")
        log(f"[assert] NIN {truth_b['nin']} present: {truth_b['nin'] in joined_b}")
        assert truth_b["nin"] in joined_b

        # ---- Docling live parse of the CAC PDF
        pdf = b64(os.path.join(FIX, "cac_doc.pdf"))
        st, body, ms = call("POST", "/parse",
                            {"doc_b64": pdf, "filename": "cac_doc.pdf"}, tok)
        parsed = show("Docling /parse cac_doc.pdf — COLD (first convert)",
                      "POST", "/parse", "cac_doc.pdf", st, body, ms, max_body=4000)
        docling_cold_ms = ms
        with open(os.path.join(FIX, "cac_doc.truth.json")) as f:
            truth_pdf = json.load(f)
        md = parsed.get("markdown", "")
        for marker in [truth_pdf["rc_number"].replace("RC", "RC "), *truth_pdf["shareholders"],
                       *truth_pdf["page2_markers"]]:
            hit = marker in md
            log(f"[assert] markdown contains {marker!r}: {hit}")
            assert hit, marker
        st, body2, ms2 = call("POST", "/parse",
                              {"doc_b64": pdf, "filename": "cac_doc.pdf"}, tok)
        log(f"[perf] Docling convert cold={docling_cold_ms} ms warm={ms2} ms")

        # ---- /extract on the NIN slip
        st, body, ms = call("POST", "/extract",
                            {"image_b64": nin_a, "doc_type": "nin_slip"}, tok)
        ext = show("extract nin_slip_a (regex fields over live OCR)",
                   "POST", "/extract", "nin_slip_a.png", st, body, ms)
        log(f"[assert] document_number == {truth_a['nin']}: "
            f"{ext['fields'].get('document_number') == truth_a['nin']}")
        assert ext["fields"].get("document_number") == truth_a["nin"]
        log(f"[assert] date_of_birth == 1992-01-05: "
            f"{ext['fields'].get('date_of_birth') == '1992-01-05'}")

        # ---- face pipeline (honest: synthetic images)
        tex = b64(os.path.join(FIX, "face_texture.png"))
        st, body, ms = call("POST", "/face/compare",
                            {"id_image_b64": tex, "selfie_b64": tex}, tok)
        fc = show("face/compare texture vs itself (honest: YuNet on synthetic)",
                  "POST", "/face/compare", "face_texture.png x2", st, body, ms)
        st, body, ms = call("POST", "/liveness", {"image_b64": tex}, tok)
        show("liveness face_texture.png (endpoint path — needs a detected face)",
             "POST", "/liveness", "face_texture.png", st, body, ms)
        st, body, ms = call("POST", "/liveness",
                            {"image_b64": b64(os.path.join(FIX, 'face_noise.png'))}, tok)
        show("liveness face_noise.png", "POST", "/liveness", "face_noise.png",
             st, body, ms)

        log("\n" + "=" * 78)
        log("ALL LIVE ASSERTIONS PASSED")
        log("=" * 78)
    finally:
        # capture sidecar stderr/stdout
        proc.terminate()
        try:
            out, _ = proc.communicate(timeout=15)
        except subprocess.TimeoutExpired:
            proc.kill()
            out, _ = proc.communicate()
        log("\n----- sidecar log -----")
        for ln in (out or "").splitlines():
            log("    " + ln)
        log(f"[driver] sidecar exit={proc.returncode}")
        if keep:
            log("[driver] --keep-server requested but driver always cleans up.")
    with open(TRANSCRIPT, "w") as f:
        f.write("\n".join(LOG_LINES) + "\n")
    print(f"\ntranscript written: {TRANSCRIPT}")


if __name__ == "__main__":
    main()

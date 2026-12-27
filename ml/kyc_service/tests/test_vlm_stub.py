"""VLM cross-validation proof (Wave 30).

Rule under test: "VLM digits are never accepted unless also present in the
OCR text." This test stands up a STUB ollama server (tiny HTTP server on an
ephemeral loopback port) whose canned /api/chat response contains a
DELIBERATELY WRONG document_number plus one that matches the OCR text, then
asserts do_extract keeps the OCR-backed field and rejects the VLM-only digit.
Heavy OCR is monkeypatched out — the contract under test is the
cross-validation logic in do_extract.

Run: python -m unittest ml/kyc_service/tests/test_vlm_stub.py -v
"""
import json
import os
import sys
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import app  # noqa: E402

GOOD_NIN = "12345678901"
WRONG_NIN = "99999999999"  # deliberately wrong — must NEVER be accepted

OCR_TEXTS = [
    "NATIONAL IDENTITY MANAGEMENT COMMISSION",
    "NIN: " + GOOD_NIN,
    "AMARA CHINWE OKAFOR",
    "Date of Birth: 05/01/1992",
]

CANNED_VLM = {
    "full_name": "Amara Chinwe Okafor",
    "date_of_birth": "1992-01-05",
    "document_number": WRONG_NIN,      # VLM hallucination: 1 digit flipped
    "expiry_date": "2032-11-17",
    "nationality": "Nigerian",
}


class _StubOllama(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        self.rfile.read(n)
        body = json.dumps({
            "model": "stub-minicpm",
            "message": {"role": "assistant", "content": json.dumps(CANNED_VLM)},
            "done": True,
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class TestVlmCrossValidation(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), _StubOllama)
        cls.port = cls.server.server_address[1]
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def _run_extract(self, ocr_texts):
        fake_ocr = {"texts": ocr_texts, "boxes": [], "scores": [0.99] * len(ocr_texts),
                    "avg_confidence": 0.99}
        env = {"OLLAMA_URL": f"http://127.0.0.1:{self.port}"}
        with mock.patch.object(app, "do_ocr", return_value=fake_ocr), \
                mock.patch.dict(os.environ, env):
            return app.do_extract("eA==", "nin_slip")

    def test_vlm_only_digit_rejected_ocr_digit_kept(self):
        out = self._run_extract(OCR_TEXTS)
        self.assertTrue(out["vlm_used"], "stub ollama should have been consulted")
        self.assertEqual(out["fields"]["document_number"], GOOD_NIN,
                         "OCR-backed NIN must win over the VLM's wrong digit")
        self.assertNotEqual(out["fields"]["document_number"], WRONG_NIN)
        self.assertNotIn(WRONG_NIN, json.dumps(out["fields"]),
                         "VLM-only digit must not appear anywhere in the result")

    def test_vlm_value_accepted_only_when_present_in_ocr(self):
        # OCR text carries the number with spaces (regex \d{11} misses it);
        # the VLM's digit string IS present in the OCR text after
        # normalisation, so it may fill the empty field.
        spaced = ["NIN: 1234 5678 901", "AMARA CHINWE OKAFOR"]
        out = self._run_extract(spaced)
        self.assertTrue(out["vlm_used"])
        # positive control: the canned VLM NIN (wrong) is NOT in this OCR
        # text, so document_number must stay empty — never the wrong digit.
        self.assertNotEqual(out["fields"].get("document_number"), WRONG_NIN)
        # DOB from VLM (1992-01-05) is also not in this OCR text → rejected.
        self.assertIsNone(out["fields"].get("date_of_birth"))

    def test_vlm_value_accepted_when_also_in_ocr(self):
        # Positive path: VLM's NIN IS in the OCR text (spaced, so the regex
        # missed it) → the empty field may be filled from the VLM.
        spaced = ["NIN: 1234 5678 901", "AMARA CHINWE OKAFOR"]
        global CANNED_VLM
        orig = dict(CANNED_VLM)
        CANNED_VLM["document_number"] = GOOD_NIN
        try:
            out = self._run_extract(spaced)
        finally:
            CANNED_VLM.update(orig)
        self.assertTrue(out["vlm_used"])
        self.assertEqual(out["fields"].get("document_number"), GOOD_NIN)

    def test_vlm_wrong_dob_rejected(self):
        out = self._run_extract(OCR_TEXTS)
        self.assertEqual(out["fields"]["date_of_birth"], "1992-01-05")
        # mutate: VLM DOB that is not in OCR must be ignored, OCR DOB stands
        global CANNED_VLM
        orig = dict(CANNED_VLM)
        CANNED_VLM["date_of_birth"] = "1988-07-23"
        try:
            out2 = self._run_extract(OCR_TEXTS)
        finally:
            CANNED_VLM.update(orig)
        self.assertEqual(out2["fields"]["date_of_birth"], "1992-01-05")


if __name__ == "__main__":
    unittest.main()

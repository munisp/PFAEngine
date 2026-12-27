"""eKYC silver-model drift guard (docs/ANALYTICS.md gap #8).

silver_kyc_sessions (models/silver/06_kyc_sessions.sql) extracts JSON keys
from the state_snapshot payload written by internal/ekyc (kind =
'ekyc.session', payload = the Go Session struct marshalled to JSON). The
extraction is defensive (TRY_CAST / COALESCE), so drift never breaks the
build — it breaks the DATA silently. This test makes drift loud instead:
it inventories the payload keys the model depends on and the JSON keys the
Go Session struct actually emits (code-level inventory, not a stale
fixture), and fails with a clear message when they diverge.

    python3 -m unittest discover analytics        # from repo root
    (test_ekyc_drift.py is the discovery shim for this file)
"""
from __future__ import annotations

import re
import sys
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
MODEL = HERE / "models" / "silver" / "06_kyc_sessions.sql"
EKYC_SRC = REPO / "internal" / "ekyc" / "ekyc.go"

_KEY_RE = re.compile(r"payload\s*->>\s*'\$\.([a-zA-Z_]+)'")
_TAG_RE = re.compile(r'`json:"([a-zA-Z_]+)[^"]*"`')


def model_payload_keys() -> set[str]:
    """JSON keys the silver model reads out of the session payload."""
    return set(_KEY_RE.findall(MODEL.read_text()))


def session_json_keys() -> set[str]:
    """JSON keys emitted by the internal/ekyc Session struct (the payload
    shape persisted via persist.Save(..., "ekyc.session", ...))."""
    src = EKYC_SRC.read_text()
    m = re.search(r"type Session struct \{(.*?)\n\}", src, re.DOTALL)
    if not m:
        raise AssertionError(
            "could not locate `type Session struct` in internal/ekyc/ekyc.go "
            "— the drift guard cannot inventory the payload shape; update "
            "ekyc_drift_test.py if the struct moved")
    return set(_TAG_RE.findall(m.group(1)))


class TestEKYCPayloadDrift(unittest.TestCase):
    def test_model_keys_exist_in_session_payload(self):
        model_keys = model_payload_keys()
        struct_keys = session_json_keys()
        # Sanity: the guard itself must be looking at a non-trivial shape.
        self.assertGreaterEqual(len(model_keys), 8)
        self.assertIn("member_id", struct_keys)
        missing = sorted(model_keys - struct_keys)
        self.assertEqual(
            missing, [],
            "eKYC payload DRIFT: silver_kyc_sessions "
            "(analytics/models/silver/06_kyc_sessions.sql) reads JSON keys "
            f"{missing} that internal/ekyc Session no longer emits "
            f"(current keys: {sorted(struct_keys)}). Either the Go struct "
            "changed (rename/remove) — then update the silver model — or "
            "the model is wrong. The lakehouse build stays green either way "
            "(TRY_CAST/COALESCE); this test exists because silent NULLs are "
            "worse than a failed build.")

    def test_model_inventory_is_complete(self):
        # The keys the model MUST surface for the gold funnel to work.
        self.assertTrue({"state", "decision", "nin_verified",
                         "bvn_verified", "liveness_score"}
                        <= model_payload_keys())


if __name__ == "__main__":  # pragma: no cover
    unittest.main()

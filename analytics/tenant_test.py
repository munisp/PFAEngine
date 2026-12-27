"""Tenant-scoping tests (docs/ANALYTICS.md gap #7).

Builds a two-tenant fixture lake and proves the gold models are grouped
by tenant_id — i.e. per-tenant rows never mix one tenant's facts into
another's (no cross-tenant leak), while analytics-svc's platform view
remains a deliberate cross-tenant AGGREGATION over those rows.

    python3 -m unittest discover analytics        # from repo root
    (test_tenant.py is the discovery shim for this file)
"""
from __future__ import annotations

import shutil
import sys
import tempfile
import unittest
from datetime import date, datetime, timezone
from pathlib import Path

import pyarrow as pa

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import duckdb  # noqa: E402

import run  # noqa: E402
from lakehouse_test import write_bronze  # noqa: E402

TS = pa.timestamp("us", tz="UTC")


def ts(y, m, d, hh=0):
    return datetime(y, m, d, hh, tzinfo=timezone.utc)


def write_two_tenant_lake(lake: Path) -> None:
    """Minimal but complete two-tenant bronze lake (t1: 2 members, t2: 1)."""
    write_bronze(lake, "person", {
        "id": ["p1", "p2", "p9"],
        "tenant_id": ["t1", "t1", "t2"],
        "full_name": ["Ada", "Bola", "Zed"],
        "dob": pa.array([date(1968, 3, 1), date(1995, 1, 1), date(1975, 6, 1)],
                        type=pa.date32()),
        "phone": ["1", "2", "9"],
        "email": ["a@x", "b@x", "z@y"],
        "category": ["ACTIVE", "ACTIVE", "ACTIVE"],
        "created_at": pa.array([ts(2024, 1, 1)] * 3, type=TS),
    })
    write_bronze(lake, "rsa_account", {
        "id": ["r1", "r2", "r9"],
        "tenant_id": ["t1", "t1", "t2"],
        "person_id": ["p1", "p2", "p9"],
        "pin": ["PIN1", "PIN2", "PIN9"],
        "pin_status": ["ISSUED"] * 3,
        "fund_id": ["FUND_T1", "FUND_T1", "FUND_T2"],
        "scheme_id": [None] * 3,
        "status": ["ACTIVE"] * 3,
        "contrib_rate_pct": [18, 18, 18],
        "opened_at": pa.array([ts(2024, 1, 5), ts(2024, 2, 1), ts(2024, 1, 5)],
                              type=TS),
    })
    write_bronze(lake, "member", {
        "id": ["m1", "m2", "m9"],
        "tenant_id": ["t1", "t1", "t2"],
        "pin": ["PIN1", "PIN2", "PIN9"],
        "nin_hash": ["h1", "h2", "h9"],
        "bvn_hash": ["x1", "x2", "x9"],
        "status": ["ACTIVE"] * 3,
        "fund_code": ["FUND_T1", "FUND_T1", "FUND_T2"],
        "created_at": pa.array([ts(2024, 1, 5)] * 3, type=TS),
    })
    write_bronze(lake, "employer", {
        "id": ["e1", "e9"],
        "tenant_id": ["t1", "t2"],
        "rc_number": ["RC1", "RC9"],
        "name": ["Acme", "Zulu"],
        "contact": [None, None],
        "remittance_terms": [None, None],
        "compliance_state": ["COMPLIANT"] * 2,
        "registered_at": pa.array([ts(2023, 12, 1)] * 2, type=TS),
    })
    write_bronze(lake, "contribution_schedule", {
        "id": ["s1", "s9"],
        "tenant_id": ["t1", "t2"],
        "employer_id": ["e1", "e9"],
        "period": ["2024-05", "2024-05"],
        "status": ["POSTED"] * 2,
        "error_summary": [None, None],
        "uploaded_at": pa.array([ts(2024, 5, 28)] * 2, type=TS),
        "posted_at": pa.array([ts(2024, 6, 1)] * 2, type=TS),
    })
    write_bronze(lake, "contribution", {
        "id": ["c1", "c2", "c9"],
        "tenant_id": ["t1", "t1", "t2"],
        "schedule_id": ["s1", "s1", "s9"],
        "rsa_pin": ["PIN1", "PIN2", "PIN9"],
        "gross_kobo": [100_000_00, 200_000_00, 700_000_00],
        "employee_kobo": [40_000_00, 80_000_00, 300_000_00],
        "employer_kobo": [60_000_00, 120_000_00, 400_000_00],
        "voluntary_kobo": [0, 0, 0],
        "is_ppp": [False] * 3,
        "created_at": pa.array([ts(2024, 5, 30)] * 3, type=TS),
    })
    write_bronze(lake, "fund", {
        "id": ["FUND_T1", "FUND_T2"],
        "tenant_id": ["t1", "t2"],
        "name": ["Fund T1", "Fund T2"],
        "currency": ["NGN", "NGN"],
    })
    write_bronze(lake, "fund_price", {
        "fund_id": ["FUND_T1", "FUND_T2"],
        "price_date": pa.array([date(2024, 6, 1)] * 2, type=pa.date32()),
        "price_kobo": [150_00, 300_00],
    })
    write_bronze(lake, "unit_holding", {
        "rsa_id": ["r1", "r9"],
        "fund_id": ["FUND_T1", "FUND_T2"],
        "units_raw": [100_000_000, 200_000_000],   # 1 unit / 2 units
    })
    write_bronze(lake, "unit_holding_snapshot", {
        "tenant_id": ["t2"],
        "member_id": ["r9"],
        "fund_id": ["FUND_T2"],
        "units_raw": [200_000_000],
        "as_of_date": pa.array([date(2024, 5, 31)], type=pa.date32()),
        "source": ["nav"],
        "created_at": pa.array([ts(2024, 5, 31)], type=TS),
    })
    write_bronze(lake, "ops_case", {
        "id": ["case-1", "case-9"],
        "tenant_id": ["t1", "t2"],
        "type": ["COMPLAINT", "FRAUD"],
        "subject": ["s1", "s9"],
        "member_id": ["m1", "m9"],
        "employer_id": ["", ""],
        "status": ["CLOSED", "OPEN"],
        "priority": ["P2", "P1"],
        "queue": ["service", "fraud"],
        "assignee": ["", ""],
        "source": ["WEB", "SYSTEM"],
        "due_at": pa.array([ts(2024, 6, 3), ts(2024, 6, 10)], type=TS),
        "sla_breached": [False, True],
        "case_json": ["{}", "{}"],
        "created_at": pa.array([ts(2024, 6, 1, 8), ts(2024, 6, 2, 9)], type=TS),
        "updated_at": pa.array([ts(2024, 6, 2, 8), ts(2024, 6, 2, 10)], type=TS),
    })
    import json
    write_bronze(lake, "state_snapshot", {
        "kind": ["ekyc.session", "ekyc.session"],
        "tenant_id": ["t1", "t2"],
        "entity_id": ["ky-1", "ky-9"],
        "payload": [
            json.dumps({"id": "ky-1", "member_id": "m1", "state": "DECIDED",
                        "decision": "AUTO_APPROVE", "nin_verified": True,
                        "bvn_verified": True, "liveness_score": 0.9,
                        "created_at": "2024-05-01T10:00:00Z",
                        "decided_at": "2024-05-01T10:05:00Z"}),
            json.dumps({"id": "ky-9", "member_id": "m9", "state": "BIOMETRIC",
                        "decision": "", "nin_verified": True,
                        "bvn_verified": False, "liveness_score": None,
                        "created_at": "2024-05-02T10:00:00Z"}),
        ],
        "updated_at": pa.array([ts(2024, 5, 1, 10), ts(2024, 5, 2, 10)], type=TS),
    })
    write_bronze(lake, "benefit_claim", {
        "id": ["bc-9"],
        "tenant_id": ["t2"],
        "rsa_id": ["r9"],
        "type": ["RETIREMENT"],
        "amount_kobo": [5_000_000_00],
        "state": ["APPROVED"],
        "submitted_by": ["m9"],
        "decided_by": ["staff-1"],
        "decision_reason": [None],
        "rule_version": ["v1"],
        "custodian_ref": [None],
        "submitted_at": pa.array([ts(2024, 5, 15)], type=TS),
        "decided_at": pa.array([ts(2024, 5, 20)], type=TS),
    })


class TwoTenantLake(unittest.TestCase):
    """Every gold model must be tenant-scoped with no cross-tenant leak."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = Path(tempfile.mkdtemp(prefix="lake-tenant-"))
        write_two_tenant_lake(cls.tmp)
        cls.con = duckdb.connect()
        cls.gold = run.build_models(cls.con, cls.tmp)

    @classmethod
    def tearDownClass(cls):
        cls.con.close()
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def q(self, sql):
        return self.con.execute(sql).fetchall()

    def test_every_gold_table_has_tenant_id(self):
        for tbl in self.gold:
            cols = {r[1] for r in self.q(f"PRAGMA table_info('{tbl}')")}
            self.assertIn("tenant_id", cols, tbl)

    def test_member_growth_is_per_tenant(self):
        rows = self.q("SELECT tenant_id, dt, new_members, total_members "
                      "FROM gold_member_growth_daily ORDER BY tenant_id, dt")
        t1 = [(str(d), n, tot) for t, d, n, tot in rows if t == "t1"]
        t2 = [(str(d), n, tot) for t, d, n, tot in rows if t == "t2"]
        # t1 opened r1 on Jan 5 and r2 on Feb 1; t2 opened r9 on Jan 5.
        self.assertEqual(t1, [("2024-01-05", 1, 1), ("2024-02-01", 1, 2)])
        self.assertEqual(t2, [("2024-01-05", 1, 1)])
        # No leak: t1's cumulative total never absorbs t2's member.
        self.assertEqual(max(tot for _, _, tot in t1), 2)

    def test_contribution_monthly_no_leak(self):
        rows = self.q("SELECT tenant_id, employer_id, gross_kobo "
                      "FROM gold_contribution_monthly_by_employer "
                      "ORDER BY tenant_id")
        self.assertEqual(rows, [("t1", "e1", 300_000_00),
                                ("t2", "e9", 700_000_00)])

    def test_fund_aum_is_per_tenant(self):
        rows = self.q("SELECT tenant_id, fund_id, aum_kobo, total_aum_kobo, "
                      "data_quality FROM gold_fund_aum_daily "
                      "ORDER BY tenant_id")
        # t1: 1 unit x 15000 (approx — no snapshot coverage for FUND_T1);
        # t2: 2 units x 30000 from the source='nav' snapshot.
        self.assertEqual(rows, [
            ("t1", "FUND_T1", 150_00, 150_00, "approx_current_units"),
            ("t2", "FUND_T2", 600_00, 600_00, "snapshot"),
        ])

    def test_case_sla_is_per_tenant(self):
        rows = self.q("SELECT tenant_id, case_type, breached_cases "
                      "FROM gold_case_sla_compliance ORDER BY tenant_id")
        self.assertEqual(rows, [("t1", "COMPLAINT", 0), ("t2", "FRAUD", 1)])

    def test_kyc_funnel_is_per_tenant(self):
        rows = self.q("SELECT tenant_id, stage, sessions FROM gold_kyc_funnel "
                      "WHERE stage IN ('started', 'auto_approved') "
                      "ORDER BY tenant_id, stage")
        self.assertEqual(rows, [("t1", "auto_approved", 1), ("t1", "started", 1),
                                ("t2", "auto_approved", 0), ("t2", "started", 1)])

    def test_retirement_pipeline_is_per_tenant(self):
        rows = self.q("SELECT tenant_id, age_band, members, approved_claims "
                      "FROM gold_retirement_pipeline "
                      "WHERE age_band = '50+ (retirement-eligible)' "
                      "ORDER BY tenant_id")
        # t1: Ada (b. 1968) — no claim; t2: Zed (b. 1975) with one
        # approved retirement claim. The claim must NOT leak into t1.
        self.assertEqual(rows, [("t1", "50+ (retirement-eligible)", 1, 0),
                                ("t2", "50+ (retirement-eligible)", 1, 1)])

    def test_platform_view_is_an_explicit_aggregation(self):
        # The platform-ops view sums per-tenant rows — it is computed at
        # query time, never stored as a '*' row (one grain, no double
        # counting).
        rows = self.q("SELECT sum(total_members) FROM ("
                      "  SELECT tenant_id, max(total_members) AS total_members"
                      "  FROM gold_member_growth_daily GROUP BY tenant_id)")
        self.assertEqual(rows[0][0], 3)  # t1: 2 + t2: 1

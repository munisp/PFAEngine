"""Lineage tests (docs/ANALYTICS.md gap #4).

lake/lineage.json is generated at run time by run.write_lineage. These
tests fail loudly when the lineage can drift:

  * a new silver/gold model FILE was added without a dependency-map entry
    (the map drives both CDC incremental rebuilds and lineage.json), or
  * a new upstream bronze/silver table was referenced without an entry.

    python3 -m unittest discover analytics        # from repo root
    (test_lineage.py is the discovery shim for this file)
"""
from __future__ import annotations

import json
import re
import shutil
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import run  # noqa: E402

SILVER_DIR = HERE / "models" / "silver"
GOLD_DIR = HERE / "models" / "gold"


def _stems(mdir: Path) -> list[str]:
    return sorted(p.stem for p in mdir.glob("*.sql"))


class TestLineageCoverage(unittest.TestCase):
    """Drift guards: model files vs run.py's curated dependency maps."""

    def test_every_silver_model_has_a_downstream_edge(self):
        for stem in _stems(SILVER_DIR):
            self.assertIn(
                stem, run.SILVER_TO_GOLD,
                f"silver model {stem!r} has no SILVER_TO_GOLD entry — add "
                f"its gold downstreams to run.py so lineage.json and CDC "
                f"incremental rebuilds stay correct")

    def test_every_gold_model_is_reachable(self):
        reachable = set()
        for golds in run.SILVER_TO_GOLD.values():
            reachable.update(golds)
        for golds in run.TABLE_TO_GOLD_DIRECT.values():
            reachable.update(golds)
        for stem in _stems(GOLD_DIR):
            self.assertIn(
                stem, reachable,
                f"gold model {stem!r} is not reachable in SILVER_TO_GOLD / "
                f"TABLE_TO_GOLD_DIRECT — add its upstream(s) to run.py")

    def test_every_referenced_bronze_table_is_mapped(self):
        mapped = set(run.TABLE_TO_SILVER) | set(run.TABLE_TO_GOLD_DIRECT)
        for mdir in (SILVER_DIR, GOLD_DIR):
            for p in mdir.glob("*.sql"):
                for tbl in re.findall(r"bronze/([a-z_]+)", p.read_text()):
                    self.assertIn(
                        tbl, mapped,
                        f"{p.name} reads bronze table {tbl!r} which has no "
                        f"TABLE_TO_SILVER / TABLE_TO_GOLD_DIRECT entry in "
                        f"run.py")

    def test_lineage_document_matches_model_files(self):
        doc = run.build_lineage(["gold_member_growth_daily"], {})
        self.assertEqual(doc["models"]["silver"], _stems(SILVER_DIR))
        self.assertEqual(doc["models"]["gold"], _stems(GOLD_DIR))
        # Every model maps to its warehouse table name.
        for stem in doc["models"]["silver"]:
            self.assertTrue(doc["tables"]["silver"][stem].startswith("silver_"))
        for stem in doc["models"]["gold"]:
            self.assertTrue(doc["tables"]["gold"][stem].startswith("gold_"))
        # The dependency map is embedded verbatim.
        deps = doc["dependencies"]
        self.assertEqual(set(deps["table_to_silver"]), set(run.TABLE_TO_SILVER))
        self.assertEqual(set(deps["silver_to_gold"]), set(run.SILVER_TO_GOLD))
        self.assertEqual(set(deps["table_to_gold_direct"]),
                         set(run.TABLE_TO_GOLD_DIRECT))
        self.assertEqual(doc["run_manifest"], "bronze/_manifest.json")

    def test_dbt_models_in_sync(self):
        # The committed dbt models (analytics/dbt/models/, gap #3) are a
        # generated artefact of the canonical SQL — regenerate and diff so
        # a canonical-model edit without re-running prepare_models.py fails
        # loudly instead of silently shipping stale dbt models.
        import importlib.util
        spec = importlib.util.spec_from_file_location(
            "prepare_models", HERE / "dbt" / "prepare_models.py")
        pm = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(pm)
        dbt_dir = HERE / "dbt" / "models"
        generated = {}
        for layer in ("silver", "gold"):
            for src in sorted((HERE / "models" / layer).glob("*.sql")):
                name, sql = pm.convert(src.read_text(),
                                       gold=(layer == "gold"))
                generated[name] = sql
        committed = {p.stem: p.read_text() for p in dbt_dir.glob("*.sql")}
        self.assertEqual(
            generated, committed,
            "analytics/dbt/models/ is stale — regenerate it with "
            "`python3 analytics/dbt/prepare_models.py`")

    def test_write_lineage_round_trip_through_lakeio(self):
        tmp = Path(tempfile.mkdtemp(prefix="lake-lineage-"))
        self.addCleanup(shutil.rmtree, tmp, True)
        doc = run.write_lineage(tmp, ["gold_member_growth_daily"],
                                {"gold_member_growth_daily": 3})
        written = json.loads((tmp / run.LINEAGE_REL).read_text())
        self.assertEqual(written, doc)
        self.assertEqual(written["gold_rows"],
                         {"gold_member_growth_daily": 3})

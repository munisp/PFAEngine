"""Generate the dbt model files under analytics/dbt/models/ from the
canonical lakehouse SQL in analytics/models/{silver,gold} (gap #3).

What the generator does per file:

  * strips the `CREATE OR REPLACE TABLE <name> AS` wrapper (dbt owns DDL;
    models are materialized='table' per dbt_project.yml),
  * rewrites the `{{LAKE}}` placeholder to dbt's `{{ var('lake') }}`,
  * rewrites `silver_*` table references in gold models to
    `{{ ref('silver_*') }}` so dbt builds the dependency DAG (and real
    lineage) instead of relying on the alphabetical ordering convention.

Usage (from the repo root):

    python3 analytics/dbt/prepare_models.py
    DBT_PROFILES_DIR=analytics/dbt dbt build \
        --project-dir analytics/dbt --vars "lake: /abs/path/to/lake"

Regenerate after any change to analytics/models/** — models/ is a build
artefact, never edit it by hand.
"""
from __future__ import annotations

import re
from pathlib import Path

HERE = Path(__file__).resolve().parent
MODELS_SRC = HERE.parent / "models"
OUT = HERE / "models"

_CREATE_RE = re.compile(
    r"CREATE\s+OR\s+REPLACE\s+TABLE\s+(\w+)\s+AS\s*", re.IGNORECASE)


def convert(sql: str, gold: bool) -> tuple[str, str]:
    """Canonical model SQL -> (dbt model name, dbt model SQL)."""
    m = _CREATE_RE.search(sql)
    if not m:
        raise ValueError("model SQL must contain CREATE OR REPLACE TABLE <name>")
    name = m.group(1)
    body = sql[m.end():].strip()
    # dbt wraps the model SELECT in its own DDL, so a trailing semicolon
    # is a syntax error there.
    body = body.rstrip().rstrip(";").rstrip()
    body = body.replace("{{LAKE}}", "{{ var('lake') }}")
    if gold:
        body = re.sub(r"\b(silver_[a-z_]+)\b",
                      lambda mm: "{{ ref('" + mm.group(1) + "') }}", body)
    header = ("-- GENERATED from analytics/models — regenerate with\n"
              "-- analytics/dbt/prepare_models.py; do not edit by hand.\n"
              "{{ config(materialized='table') }}\n\n")
    return name, header + body + "\n"


def main() -> None:
    OUT.mkdir(exist_ok=True)
    # Stale generated files must not survive a model rename/delete.
    for p in OUT.glob("*.sql"):
        p.unlink()
    count = 0
    for layer in ("silver", "gold"):
        for src in sorted((MODELS_SRC / layer).glob("*.sql")):
            name, sql = convert(src.read_text(), gold=(layer == "gold"))
            (OUT / f"{name}.sql").write_text(sql)
            count += 1
    print(f"generated {count} dbt models into {OUT}")


if __name__ == "__main__":
    main()

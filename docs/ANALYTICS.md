# Analytics & Lakehouse — Maturity Assessment and Architecture

## 1. Pre-change maturity assessment (honest score)

| Capability | Score (0–10) | Evidence |
|---|---|---|
| **Lakehouse** | **1 / 10** | No general lakehouse existed. The only parquet zone was `ml/pfa_ml/extract.py`: two hard-coded tables (`contribution`, `rsa_account`) pulled into a `training/` zone for FraudFusion only. No bronze/silver/gold layering, no partitioning, no watermarks, no reuse outside ML, no failure isolation (one bad table aborts the extract), no BI access path. |
| **Advanced analytics / OLAP** | **3 / 10** | Real ML existed (fraud model, drift, registry, KGQA) — genuine analytical capability — but there was **no OLAP engine, no BI query layer, no business aggregates** (no AUM series, no SLA compliance, no funnel, no employer health). Operational questions were answered by clicking through CRUD queues, not by querying a metrics model. |
| **Data viz / dashboards** | **2 / 10** | The staff portal has competent *operational* views (cases, recon, funds NAV with a hand-rolled SVG sparkline) but zero analytics dashboards, no Grafana/Metabase/Superset, no charting beyond one sparkline. |

**Net**: strong transactional core, real ML, but no analytical data plane.

## 2. What was built (post-change state)

| Capability | Score | What now exists |
|---|---|---|
| **Lakehouse** | **6 / 10** | Medallion lakehouse in `analytics/`: bronze = every operational table (enumerated by parsing `db/migrations/*.sql` — new migrations land automatically) extracted to hive-partitioned parquet `lake/bronze/<table>/dt=YYYY-MM-DD/`, incremental watermarks for append-only/mutable tables, full-refresh idempotent partitions for small dimensions, per-table fault isolation with a run manifest. Silver = cleaned/typed/deduped conformed models in DuckDB SQL. Gold = 7 business aggregates. Compute is DuckDB (zero-infra OLAP) reading parquet directly. |
| **Advanced analytics / OLAP** | **6 / 10** | DuckDB OLAP over the lake; gold models for member growth, contribution monthly by employer, fund AUM daily, case SLA compliance, KYC funnel, employer remittance health, retirement pipeline; gold exported back to Postgres schema `analytics` so any SQL tool can query it; `analytics-svc` (:8097) exposes read-only JSON over the gold schema with a fail-closed 503 contract. |
| **Data viz / dashboards** | **6 / 10** | Grafana-as-code (`deploy/grafana/provisioning`): env-driven Postgres datasource + 3 dashboards (platform-overview, operations, employer-health) auto-provisioned; staff-portal `Analytics` view with stat cards, hand-rolled SVG charts (matching the codebase's existing no-chart-library convention), KYC funnel, employer health and fund AUM tables. |

Scores are deliberately not 9–10: see §5 gaps.

## 3. Data flow

Least-privilege credentials (db/migrations/0016_analytics_read_role.sql):
the pipeline no longer uses the postgres superuser. The bronze extract
(SELECT-only over the operational tables) connects as `pfaengine_read`
via `ANALYTICS_READ_DATABASE_URL` (flag `--read-dsn`); the gold export
(CREATE/DROP/COPY inside the `analytics` schema only) connects as
`pfaengine_analytics` via `ANALYTICS_DATABASE_URL` (flag
`--export-dsn`). Both fall back to `--dsn`/`DATABASE_URL` for local dev.
analytics-svc and the Grafana datasource read `analytics.*` as
`pfaengine_read`. Role bootstrap (passwords) is in
docs/RUNBOOK-DB.md "First-time setup".

```
┌────────────────────────────────────────────────────────────────────┐
│ Postgres 18 (OLTP — migrations 0001..0016, integer kobo, DA-03)    │
└──────────────┬─────────────────────────────────────────────────────┘
               │ psycopg2 as pfaengine_read (SELECT-only),
               │ per-table fault isolation, watermarks
               ▼
   lake/bronze/<table>/dt=YYYY-MM-DD/*.parquet      (raw, hive-partitioned)
               │ duckdb read_parquet(hive_partitioning=1, union_by_name)
               ▼
   silver_*  (members, contributions, employers, cases, funds_nav,
              kyc_sessions — deduped by PK, latest partition wins)
               │ models/gold/*.sql
               ▼
   gold_*    (member_growth_daily, contribution_monthly_by_employer,
              fund_aum_daily, case_sla_compliance, kyc_funnel,
              employer_remittance_health, retirement_pipeline
              — all grouped by tenant_id since Wave 29; the platform
              view is a query-time aggregation, no '*' rows)
               │ run manifest (bronze/_manifest.json) + lineage.json
               │ (models inventory + dependency map) written every run
               │ psycopg2 as pfaengine_analytics (0016): full-refresh
               │ export (CREATE SCHEMA IF NOT EXISTS analytics;
               │ drop+create per table inside one transaction)
               ▼
┌──────────────────────────┴─────────────────────────────────────────┐
│ Postgres schema `analytics`  — the governed BI interface           │
└──────┬───────────────────────────────────┬─────────────────────────┘
       ▼                                    ▼
  Grafana :3001                      analytics-svc :8097
  (provisioned dashboards:           (read-only JSON; 503
   platform-overview, operations,     ANALYTICS_NOT_READY until
   employer-health)                   populated — never fake data)
                                            ▼
                                     staff-portal Analytics view
```

Design decisions and why:

- **Postgres as the serving layer, not parquet.** BI tools and the portal
  query `analytics.*` in Postgres: credentials stay governed, the read
  path is identical to every other service, and parquet remains an
  internal lake implementation detail.
- **DuckDB for silver/gold compute.** Zero additional infrastructure,
  excellent parquet + hive-partition support, and the SQL files are
  portable to Spark/Trino later if volumes demand it.
- **Full refresh, one transaction per gold table.** Readers never see a
  half-loaded or empty table; the analytics schema is always consistent.
- **Fail-closed everywhere.** analytics-svc returns 503 when the schema
  is missing; the staff view renders setup instructions instead of fake
  charts; bronze extraction degrades per-table rather than aborting.
- **Integer kobo / basis points end-to-end**, naira only at presentation.

## 4. Refresh cadence options

| Mode | How | Latency | When to use |
|---|---|---|---|
| **One-shot** | `docker compose run analytics-run` or `python3 analytics/run.py --dsn … --lake ./lake` | manual | dev, demos, ad-hoc |
| **Nightly cron (recommended default)** | cron/systemd timer running the compose one-shot or the CLI | T+1 day | PenCom-style reporting cadence; contributions post in batches anyway |
| **Hourly cron** | same, `0 * * * *` | ~1 h | ops dashboards during business hours |
| **Continuous (future)** | Debezium CDC from Postgres WAL → existing Kafka → streaming sink into bronze | seconds | when ops needs near-real-time SLA/fraud dashboards |

Incremental extraction is watermark-based (`updated_at`/event-time
columns), so hourly runs stay cheap; full-refresh dimensions are small.

## 5. Remaining gaps (honest list — Wave 29 closed #3–#8 below)

1. **No streaming CDC yet.** Bronze is micro-batch per run. Upgrade path:
   Debezium on the existing Kafka cluster writing change events into
   bronze; silver/gold SQL is already replay-safe (PK dedupe). (A CDC
   consumer now exists — see docs/CDC.md — but the Debezium source
   connector is the remaining piece.)
2. **Gold is full-refresh.** Fine at current volumes; at ~10⁸ ledger rows
   move gold to incremental merges or a columnar store. (`run.py
   --incremental` already rebuilds only models whose upstream bronze
   tables have new CDC events — see docs/CDC.md — but each rebuilt model
   is still a full pass over its inputs.)
3. ~~No dbt.~~ **Built (Wave 29).** A ready-to-use dbt-duckdb profile
   ships in `analytics/dbt/` (see §7). The canonical models stay in
   `analytics/models/**` (run.py remains the production path); the dbt
   models are generated artefacts, drift-guarded by a unit test.
4. ~~No data catalog / governance layer.~~ **Partially built (Wave 29).**
   `lake/lineage.json` is generated at run time by `run.write_lineage`
   (silver/gold model inventory, the table→model dependency map, the
   run-manifest reference, per-gold row counts). A drift-detecting test
   (`analytics/lineage_test.py`) fails when a new model file or upstream
   table is added without a dependency-map entry. Still no OpenLineage/
   DataHub integration.
5. ~~`unit_holding` has no history.~~ **Built (Wave 29).**
   `unit_holding_snapshot` (db/migrations/0043) is an append-only (WORM)
   as-of-date holdings table. Populated two ways:
   (a) *going forward* — the fund-pricing NAV path
   (`internal/funds` PublishNAV → `internal/store.HoldingSnapshotRepo`)
   appends the tenant's positions on every NAV publication
   (`source='nav'`); same-day re-publication is first-write-wins
   (ON CONFLICT DO NOTHING behind the WORM trigger), corrections are new
   as-of dates;
   (b) *backfill* — the migration itself derives historical positions
   from the WORM contribution ledger and decided retirement claims,
   unitized at the fund NAV in effect on the cash date
   (`source='backfill'`). Rows that cannot be derived honestly (no NAV
   at/before the cash date, contribution not matched to an RSA) are
   simply **absent** — no fabrication. `gold_fund_aum_daily` uses the
   latest snapshot per member at/before each price date and carries a
   `data_quality` column (`'snapshot'` vs `'approx_current_units'`) so
   dates without snapshot coverage are explicitly flagged instead of
   silently using current units × historical NAV. **Residual:** those
   flagged dates remain approximations by construction.
6. ~~No object-storage lake.~~ **Built (Wave 29).** `analytics/lakes3.py`
   adds an optional S3 write-through mirror (stdlib-only SigV4, mirroring
   `internal/blobstore` semantics): `LAKE_S3_BUCKET / LAKE_S3_ENDPOINT /
   LAKE_S3_ACCESS_KEY / LAKE_S3_SECRET_KEY` enable it, partial config is
   an error naming the missing vars, fail-soft on mirror errors unless
   `LAKE_S3_REQUIRED=true`, tmp+rename mirrored as a single atomic PUT +
   stale-tmp cleanup. Reads stay local (the mirror is the durable copy,
   never the read path). The pre-existing `LAKE_URI` OpenDAL backend
   remains available for fully remote lakes.
7. ~~Analytics schema is cross-tenant.~~ **Built (Wave 29).** Every gold
   table is now grouped by `tenant_id` — per-tenant rows only, with the
   platform-ops view as an explicit cross-tenant **aggregation at query
   time** (analytics-svc and the Grafana dashboards). There are no `'*'`
   rows: one grain, no double counting. analytics-svc gained an optional
   `?tenant=` filter on all metric endpoints (shape-validated, always a
   bind parameter; an unknown tenant yields an empty result, never a
   cross-tenant leak — proven by a live two-tenant test).
8. ~~eKYC silver model drift is a manual sync point.~~ **Built
   (Wave 29).** `analytics/ekyc_drift_test.py` inventories the JSON keys
   `silver_kyc_sessions` depends on against the actual `internal/ekyc`
   `Session` struct json tags and fails with a clear message on drift
   (the extraction stays defensive at runtime; the test makes drift a
   build failure instead of silent NULLs).

## 6. Verification

- `python3 -m unittest discover analytics` — fixture-lake tests prove
  every silver + gold model executes in in-memory DuckDB and produces
  correct numbers (dedupe ordering, kobo AUM math, SLA bps, funnel
  counts); Postgres export test guarded by `TEST_DATABASE_URL`.
  Additional Wave-29 suites discovered the same way:
  - `tenant_test.py` — two-tenant fixture lake proving every gold model
    is tenant-scoped with no cross-tenant leak;
  - `lineage_test.py` — lineage.json structure + dependency-map drift
    guards + dbt-model sync guard;
  - `ekyc_drift_test.py` — eKYC payload-shape drift guard (gap #8);
  - `lakes3_test.py` — S3 mirror semantics with an injected fake
    transport (no real S3 in unit tests) plus a live smoke against an
    in-process path-style fake;
  - `lakehouse_test.py` — `data_quality` flag on `gold_fund_aum_daily`
    (snapshot vs approx_current_units);
  - `compact_test.py` — small-file compaction (merge correctness,
    row-group targets, dry-run, CDC-partition exclusion, lineage entry);
  - `pgcdc_test.py` — micro-batch window: byte-budget clipping at COMMIT
    boundaries, transaction-straddle peek growth, idle backoff.
- `go build ./cmd/analytics-svc/ && go test ./cmd/analytics-svc/` —
  handler tests with an in-memory fake querier (fail-closed 503, unknown
  metric 400, `?tenant=` validation/passthrough), plus a live
  two-tenant no-leak test against `TEST_DATABASE_URL`.
- `go test ./internal/funds/ ./internal/store/` — NAV-path holdings
  snapshot hook (fake sink + failure-can't-break-NAV) and the Postgres
  first-write-wins repo test (guarded by `TEST_DATABASE_URL`).
- All dashboard JSON parses; compose + provisioning YAML parses.

## 6.1 Performance (Wave 31)

Measured numbers, reproduction commands and the full knob list live in
**docs/LAKEHOUSE-PERF.md**. Summary of what changed:

- **Parquet writes** (`lakeio.write_parquet`, used by extract, CDC and
  compaction): default compression is now **zstd** (~2× smaller lake at
  equal write speed), env-overridable via `LAKE_PARQUET_COMPRESSION` /
  `LAKE_PARQUET_ROW_GROUP_SIZE`.
- **DuckDB execution** (`run.py`): `preserve_insertion_order=false` by
  default (safe here — measured −5% build time at 500k contribution
  rows), `ANALYTICS_DUCKDB_THREADS` / `ANALYTICS_DUCKDB_MEMORY` knobs.
  Partition pruning is verified (`EXPLAIN` reports `Scanning Files:
  1/30` on a dt-filtered scan; ~10× vs full scan at 3M rows).
- **Small-file compaction** (`analytics/compact.py`): merges the
  per-run incremental extract files of each bronze partition into one
  file with a target row-group size (staged swap, `--dry-run`,
  `lineage.json` entry). Measured: 60 files → 1, −62% bytes, 3.1×
  faster partition scan.
- **CDC micro-batching** (`pgcdc.py`): `--batch-size` /
  `--max-batch-bytes` / idle backoff with exact peek-then-commit
  durability (docs/CDC.md "Micro-batching"). Measured 2× throughput
  going from 100 → 2,000 rows/batch at 20k live changes.

## 7. dbt (optional adoption path — gap #3)

The production path stays `analytics/run.py` over the canonical SQL in
`analytics/models/**`. For teams that want dbt's lineage/DAG and
tests-as-code, a ready-to-use dbt-duckdb profile ships in
`analytics/dbt/`:

```
analytics/dbt/
  dbt_project.yml      # vars.lake = $LAKE_DIR (the {{LAKE}} substitute)
  profiles.yml         # duckdb target; DBT_DUCKDB_PATH overrides the file
  prepare_models.py    # regenerates models/ from analytics/models/**
  models/              # GENERATED — do not edit; regenerate instead
```

Usage:

```bash
pip install dbt-duckdb
python3 analytics/dbt/prepare_models.py
DBT_PROFILES_DIR=analytics/dbt DBT_DUCKDB_PATH=/tmp/lake.duckdb \
  dbt build --project-dir analytics/dbt --vars "lake: /abs/path/to/lake"
```

The generator strips the `CREATE OR REPLACE TABLE` wrapper (dbt owns DDL,
materialized='table'), rewrites `{{LAKE}}` → `{{ var('lake') }}` and
`silver_*` references → `{{ ref(...) }}`, so dbt builds the real
dependency DAG. `analytics/lineage_test.py` fails if `models/` drifts
from the canonical SQL. **Verified live (Wave 29):** `dbt build` with
dbt-duckdb 1.12.0 (duckdb 2.0.1 in an isolated `--target` install, the
pinned repo duckdb untouched) against the unit-test fixture lake —
**13/13 models PASS**, and the dbt-built `gold_fund_aum_daily` matches
the unit-test numbers exactly (30000 approx / 7500 snapshot / 16000
snapshot kobo).

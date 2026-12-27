# CDC Pipeline — Debezium / pgcdc → Bronze Parquet → Incremental Models

Near-real-time change data capture feeding the analytics lakehouse
(analytics maturity 6 → 8). Additive to the nightly full refresh: if any
part of the CDC path is down, `analytics/run.py` without `--incremental`
still works end-to-end from Postgres.

There are **two source adapters** feeding the *same* bronze apply /
compaction machinery (`cdc_consumer.CDCApplier`) and the same
watermark format:

| Adapter | Source | When to use |
|---|---|---|
| **Debezium** (`cdc_consumer.py`) | Kafka topics from Debezium Connect (pgoutput) | Production / staging — the full deploy/debezium stack (docker) |
| **pgcdc** (`analytics/pgcdc.py`) | Postgres logical decoding via the built-in **test_decoding** plugin (SQL-level slot functions, psycopg2 only) | Docker-less dev/CI, small installs — no Kafka, no Connect. **This is the adapter verified live in Wave 29** (see *Live evidence* below) |

Both adapters produce the same internal event dicts
(`table, op, row, lsn, source_ts`) and call the shared
`CDCApplier.handle_event`, so everything downstream — compacted bronze
partitions, `cdc_watermark.json`, `run.py --incremental`, the
`/v1/analytics/cdc-status` surface — is adapter-agnostic.

## Architecture

```
┌───────────────────────────────────────────────────────────────────────┐
│ Postgres 15/16 (postgis)  wal_level=logical, publication pfaengine_pub│
│                        replication slot debezium_slot / pgcdc_slot    │
└───────┬───────────────────────────────────────────┬───────────────────┘
        │ pgoutput logical decoding (WAL)           │ test_decoding plugin
        ▼                                           │ (peek-then-commit,
┌───────────────────────────────┐   Connect REST    │  see below)
│ Debezium Connect 2.7          │   :8083           ▼
│ connector pfaengine-          │   (register.sh)  ┌──────────────────────┐
│   postgres-source             │                  │ analytics/pgcdc.py   │
└───────────────┬───────────────┘                  │ (psycopg2 only — no  │
                │ JSON events                      │  Kafka, no docker)   │
                ▼                                  └──────────┬───────────┘
        Kafka topics  pfaengine.public.<table>                │
                │                                             │
                ▼                              same event dicts, shared
┌───────────────────────────────┐  batch commit: 500 events or 10 s
│ analytics/cdc_consumer.py     │  upsert/delete by primary key
│ (kafka-python, pyarrow)       │  compacted current-state partition:
└───────────────┬───────────────┘  bronze/<table>/dt=9999-12-31/
                │                  part-cdc.parquet (atomic rename)
                ▼
        lake/bronze/...  +  bronze/cdc_watermark.json
                │                    (offsets, LSN, per-table seq)
                ▼
┌───────────────────────────────┐  --incremental: rebuild only models
│ analytics/run.py              │  whose upstream tables have new events
│ (DuckDB silver/gold subset)   │  (dependency map in run.py; unknown
└───────────────┬───────────────┘   table ⇒ conservative FULL rebuild)
                │ transactional swap of affected gold tables only
                ▼
        Postgres schema `analytics`
                │
                ▼
        analytics-svc :8097
        GET /v1/analytics/cdc-status  (lag/freshness from the watermark
                                       file via CDC_WATERMARK_PATH)
```
┌───────────────────────────────┐  batch commit: 500 events or 10 s
│ analytics/cdc_consumer.py     │  upsert/delete by primary key
│ (kafka-python, pyarrow)       │  compacted current-state partition:
└───────────────┬───────────────┘  bronze/<table>/dt=9999-12-31/
                │                  part-cdc.parquet (atomic rename)
                ▼
        lake/bronze/...  +  bronze/cdc_watermark.json
                │                    (offsets, LSN, per-table seq)
                ▼
┌───────────────────────────────┐  --incremental: rebuild only models
│ analytics/run.py              │  whose upstream tables have new events
│ (DuckDB silver/gold subset)   │  (dependency map in run.py; unknown
└───────────────┬───────────────┘   table ⇒ conservative FULL rebuild)
                │ transactional swap of affected gold tables only
                ▼
        Postgres schema `analytics`
                │
                ▼
        analytics-svc :8097
        GET /v1/analytics/cdc-status  (lag/freshness from the watermark
                                       file via CDC_WATERMARK_PATH)
```

## Why the compacted-partition apply strategy

Silver models dedupe bronze by primary key with
`row_number() OVER (PARTITION BY pk ORDER BY dt DESC)` across **all**
partitions. The consumer therefore maintains one **compacted
current-state partition** per table at `dt=9999-12-31` containing the
complete current state of the table, and — crucially — **removes the
table's legacy extract partitions on first compaction**, because the
compacted partition is a strict superset of them. Deletes are physical
removals: with only one partition per CDC table, no tombstone markers
are needed and the silver/gold SQL is completely unchanged.

Alternatives considered:

- *Keep legacy partitions alongside the compacted one*: deleted rows
  resurrect — a partition that lacks a key cannot mask that key's row in
  an older partition. Rejected (correctness).
- *Append CDC events as new dt-partitions*: same resurrection problem,
  plus every silver model would need tombstone awareness. Rejected.
- *Tombstone marker column (`__deleted`) + silver filters*: works, but
  the column must exist in at least one file or DuckDB errors, so
  full-refresh-only deployments and fixture lakes break unless
  extract_full.py and every fixture also write the column. Too invasive;
  rejected.
- *Rewrite only the affected dt-partition*: events carry no partition
  key, so "affected partition" is ill-defined for updates. Rejected.

The chosen design is whole-table rewrite per flush: O(table size) I/O
per batch, trivially idempotent (upsert/delete by PK), and correct under
replay. Raw per-day extract history for CDC tables is discarded after
compaction — acceptable because Postgres remains the system of record
and bronze is a staging zone, not an archive (full-refresh tables were
already replaced daily). If a table grows beyond comfortable rewrite
cost, switch that table to a keyed store or increase `flush_seconds`.

**Full-refresh interplay:** `run.py` (default mode) deletes
`dt=9999-12-31` partitions for every table the extract succeeded on —
the fresh extract is authoritative — and the consumer re-seeds from the
new partitions on the next event. Tables the extract *failed* on keep
their CDC state (stale CDC beats an empty placeholder).

## Bring-up runbook

```bash
# 1. One-time Postgres prerequisites (see deploy/debezium/README.md):
#    - wal_level=logical (compose command override or ALTER SYSTEM+restart)
#    - migration 0011_cdc.sql: REPLICA IDENTITY FULL + CREATE PUBLICATION

# 2. Start the CDC profile (lead merges deploy/debezium/docker-compose.debezium.yml)
docker compose --profile cdc up -d connect cdc-consumer
#    — OR, without docker (dev/CI):
#    python3 analytics/pgcdc.py --dsn postgres://... --lake ./lake &

# 3. Register the connector (idempotent PUT)
bash deploy/debezium/register.sh
#    First registration takes an initial snapshot (snapshot.mode=when_needed)
#    and emits it as __op=r events — the consumer seeds bronze from them.

# 4. Run incremental model builds (cron/systemd or after consumer flush)
python3 analytics/run.py --lake /lake --skip-extract --incremental \
    --dsn postgres://postgres:pfaengine@postgres:5432/pfaengine
```

## Source adapter B: pgcdc (test_decoding, docker-less)

`analytics/pgcdc.py` consumes the same logical slot directly through
Postgres's SQL-level decoding functions — no Kafka, no Connect, no
docker. It exists so dev machines and CI can run the *entire* CDC path
(bronze apply → watermark → incremental models → cdc-status) against
nothing but Postgres.

```bash
python3 analytics/pgcdc.py --dsn postgres://... --lake ./lake --once   # drain & exit
python3 analytics/pgcdc.py --dsn postgres://... --lake ./lake          # follow
```

**Peek-then-commit durability contract.** Each loop iteration:

1. `pg_logical_slot_peek_changes(slot, NULL, N)` — reads up to N changes
   **without consuming** them; `confirmed_flush_lsn` does not move.
2. The batch is applied and **flushed durably** to bronze parquet
   (atomic rename) plus the CDC watermark.
3. **Only then** the slot is advanced past the flushed LSN via
   `pg_logical_slot_get_changes` (the consuming call).

Crash window: dying between (2) and (3) replays the window on restart —
safe because the compacted-partition apply is idempotent (upsert/delete
by PK), so replay converges to the same bronze state. Advancing *before*
flushing would instead lose the window on crash; peek-then-commit trades
exactly-once for at-least-once-plus-convergence, same as the Kafka path
(offsets are committed after flush there too). `--no-slot-advance`
exists to demonstrate this window in tests and live runs (the next run
replays and must converge).

**Micro-batching (Wave 31).** Each poll is bounded three ways, all
preserving the peek-then-commit contract exactly — the slot is never
advanced past an unflushed change, and never past an *uncommitted*
transaction:

- **max rows** (`--batch-size`, default 500): the peek window. This is
  the primary flush-frequency knob — every flushed window rewrites the
  compacted partition of each touched table, so larger batches amortise
  the O(table) rewrite (measured: 2× throughput going from 100 to 2000
  rows/batch at 20k changes — see docs/LAKEHOUSE-PERF.md §6).
- **max bytes** (`--max-batch-bytes`, default 0 = unbounded): the
  peeked window is clipped to the largest prefix of *complete
  transactions* whose decoded payload fits the budget, cutting only at
  COMMIT lines. If even the first transaction exceeds the budget it is
  taken whole (progress beats budget; the alternative is a stuck slot).
  Rows beyond the cut are simply not consumed — the next poll re-peeks
  them from the slot. Durability is unchanged: flush → advance.
- **transaction-straddle growth**: a peek that ends mid-transaction can
  never be advanced (consuming a mid-transaction prefix would drop that
  transaction's tail forever). When a single committed transaction has
  more rows than the window, pgcdc doubles the peek limit
  (100 → 200 → …, logged, loudly past 64×) until the trailing COMMIT is
  visible, then processes the transaction whole. Peeking is
  non-consuming, so re-peeking a larger window is free.
- **idle backoff** (`--idle-backoff` / `--max-poll-seconds`, defaults
  2.0 / 10×`--poll-seconds`): empty polls sleep exponentially longer
  (1 s → 2 s → 4 s … capped), so an idle slot costs ~0 polling load
  while a busy slot resets to `--poll-seconds` immediately.

**test_decoding specifics vs pgoutput/Debezium:**

- **Publications are ignored** by test_decoding — it decodes every
  table in the database. pgcdc therefore filters changes client-side to
  the tables of `pfaengine_pub` (read live from
  `pg_publication_tables`). pgoutput pushes this filter to the server.
- **Text output, not binary**: rows arrive as
  `table public.X: INSERT: col[type]:val ...`. pgcdc types ints and
  booleans from the inline type names; everything else stays a string
  and is coerced to the existing bronze column types by the same
  `_coerce_value` used for Debezium JSON. UPDATE prints
  `old-key: ... new-tuple: ...`; the new tuple is applied.
- **REPLICA IDENTITY FULL (0011) is what makes deletes correct** here:
  DELETE lines carry the full old row, so the PK is always present.
- **No initial snapshot** (`snapshot.mode` equivalent): pgcdc seeds from
  the existing bronze extract partitions on first flush — exactly like
  the Kafka consumer seeding from Debezium's `__op=r` snapshot events.
  Run one full refresh before enabling pgcdc.
- **TRUNCATE** carries no row images under test_decoding; pgcdc logs a
  loud warning and requires a full refresh of that table.
- **pgoutput vs test_decoding**: pgoutput is the production protocol
  (server-side publication filtering, typed binary tuples, two-phase
  commit support). test_decoding ships in `postgresql-contrib`, needs
  no extra infra, and is ideal for dev/CI — at the cost of text
  parsing, client-side filtering, and no snapshot phase.

## Monitoring

- `GET http://analytics-svc:8097/v1/analytics/cdc-status` — consumer
  watermark: global `seq`, last LSN, per-table event counts and
  `lag_seconds` (wall clock since last apply). Alert when
  `lag_seconds` exceeds the freshness SLO while traffic is flowing.
- `curl -s localhost:8083/connectors/pfaengine-postgres-source/status` —
  connector/task state must be RUNNING.
- Postgres: `SELECT slot_name, active, pg_wal_lsn_diff(pg_current_wal_lsn(),
  confirmed_flush_lsn) AS retained_bytes FROM pg_replication_slots;`

## Failure modes and recovery

| Failure | Symptom | Recovery |
|---|---|---|
| Kafka / Connect down (Debezium adapter) | cdc-status `lag_seconds` grows; WAL retained by slot | Fix infra; consumer resumes from committed group offsets. Analytics unaffected (nightly full refresh still runs). |
| pgcdc crash between bronze flush and slot advance | on restart the same window is re-peeked and replayed | **By design** (peek-then-commit): upsert/delete by PK is idempotent, so the compacted partition converges to the same state; the watermark `seq` may double-count the replayed window (counters only, never correctness). Verified live in Wave 29 (see below). |
| pgcdc slot dropped / WAL expired past `confirmed_flush_lsn` | `pg_logical_slot_peek_changes` errors "replication slot does not exist" | pgcdc recreates the slot on startup, but a fresh slot only sees NEW changes — deletes that happened while the slot was gone would linger. Run one **full refresh** (`run.py` without `--incremental`): it clears the `dt=9999-12-31` partitions and pgcdc re-seeds from the new extract. |
| TRUNCATE on a published table (pgcdc) | consumer logs `TRUNCATE ... row images unavailable` | Run a full refresh of that table (test_decoding emits no row images for TRUNCATE). |
| **Slot invalidated / dropped** (`debezium_slot` deleted, or WAL expired past `confirmed_flush_lsn` — slot bloat after long outage) | connector fails with "replication slot ... does not exist" or inconsistent snapshot errors | `register.sh` re-registers (snapshot.mode=when_needed re-snapshots when the slot has no position). A re-snapshot only replays rows that still EXIST — rows deleted from Postgres while the slot was dead would linger in the compacted partitions, so also run one **full refresh** (`run.py` without `--incremental`): it clears the `dt=9999-12-31` partitions and the consumer re-seeds from the snapshot. |
| Poison event | connector logs (errors.tolerance=all) and advances; the row is stale in bronze | Row heals on next update of that row, or on the nightly full refresh. Fix the cause, then optionally re-snapshot the table. |
| Consumer crash mid-batch | offsets not committed ⇒ batch replays | Safe: upsert/delete by PK is idempotent; the compacted partition converges to the same state. |
| Watermark file lost | `--incremental` finds no watermark | Automatic full rebuild fallback (logged). |
| Debezium schema change (new column) | extra keys in events | Consumer keeps unknown columns (schema-evolving union in `apply_events`). **No automatic migration** — add the column via a migration + full refresh to type it properly. |

**Slot bloat warning:** an inactive logical replication slot pins WAL
forever — this is also what guarantees zero-loss resume while a
consumer is down. If CDC is decommissioned, DROP the slot
(`SELECT pg_drop_replication_slot('debezium_slot')` /
`('pgcdc_slot')`) or Postgres will fill its disk. Monitor
`pg_replication_slots` retained bytes in production.

## Live evidence (Wave 29 — pgcdc, docker-less)

Verified live on an isolated Postgres 15 (`wal_level=logical`,
`max_replication_slots=4`) with the platform migrations applied
(0010_postgis skipped, 0011_cdc applied). Full transcript:
`docs/cdc-live-transcript.txt`; CI wiring: `pgcdc-live` job in
`.github/workflows/live-stack.yml`.

- **Baseline**: full refresh seeded bronze + gold
  (`gold_contribution_monthly_by_employer`: E1=300000 kobo/2 rows,
  E2=300000 kobo/1 row; `gold_member_growth_daily` total=3).
- **Window 1 (UPDATE + DELETE + member UPDATE)** → `pgcdc --once`
  applied 3 events (contribution ×2, member ×1), slot advanced to the
  flushed LSN; `run.py --skip-extract --incremental` rebuilt only the
  affected models → E1=350000/2, E2 row **gone** (delete is physical —
  tombstone semantics verified), member growth unchanged.
- **Resume proof**: consumer stopped, 5 more changes written (INSERT
  person/member/rsa_account/contribution + DELETE member), slot pinned
  the WAL (`retained_bytes` grew while `active=f`); consumer restart
  replayed everything with **zero loss** → E1=400000/3,
  total_members=4, and the deleted registry row absent from bronze.
- **Crash-window replay**: window 3 flushed with `--no-slot-advance`
  (simulated crash between flush and slot commit), then re-consumed —
  same window replayed and **converged to identical state**
  (E1=410000/3 before and after; bronze row count and `sum(gross_kobo)`
  identical). A final incremental run with no new events was a no-op.
- **cdc-status**: analytics-svc serving
  `CDC_WATERMARK_PATH=<lake>/bronze/cdc_watermark.json` returned
  `cdc_enabled=true, status=ok` with the slot LSN, per-table event
  counts and `lag_seconds` (transcript §14).

## What this does NOT do

- **No exactly-once into gold.** CDC → bronze is at-least-once with
  idempotent upserts (converges); bronze → gold is a deterministic
  rebuild of affected models with a transactional per-table swap.
  Gold readers may briefly see the previous consistent state — never a
  torn one.
- **No automatic schema evolution.** New columns flow through as
  strings/extras; type changes and drops require a migration + full
  refresh.
- **No CDC for the full table set.** Only the 12 analytics-relevant
  tables are published. Adding a table = extend the publication,
  `table.include.list`, the dependency map in `run.py`, and re-register.
- **No sub-second latency.** Flush granularity is 500 events / 10 s plus
  model rebuild time; "near-real-time" here means tens of seconds.

## Maturity justification: 6 → 8

| Capability | Was (6) | Now (8) |
|---|---|---|
| Ingestion | Scheduled full/watermark extract only | + continuous CDC from WAL (Debezium/pgoutput) with snapshot + streaming phases |
| Freshness | Nightly/hourly batch | Seconds-to-minute bronze freshness; gold freshness bounded by flush + model rebuild |
| Incremental compute | Watermark-based extract, full model rebuild | Model-level incremental rebuild driven by a table→model dependency map; affected gold tables only, transactionally swapped |
| Observability | Run manifest | + durable consumer watermark (offsets/LSN/per-table seq) and an HTTP lag surface on analytics-svc |
| Failure posture | Per-table extract isolation | + idempotent replay-safe apply, poison-event tolerance at the connector, automatic full-refresh fallback everywhere |

Not 9–10: no exactly-once into gold, no schema-evolution automation,
whole-table rewrite cost model, and the dependency map is curated code
(backstopped by a drift-detecting test) rather than derived at runtime.

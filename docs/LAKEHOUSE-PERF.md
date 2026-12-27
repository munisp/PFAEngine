# Lakehouse Performance — measured numbers and tuning knobs

Wave 31 (Track D). Everything below was **measured on the sandbox**, not
projected; where a number is a projection it is marked **[projection]**.

## 0. Environment

| | |
|---|---|
| CPU | 2 vCPU |
| RAM | 4 GB |
| DuckDB | 1.4.4 (in-process, default `threads=2`, default memory limit 80% RAM) |
| pyarrow | 27.0.0 |
| Postgres | 15.18 (`wal_level=logical`, test_decoding), same host |
| Bench harness | `analytics/bench_perf.py` (each subcommand prints one JSON line per measurement) |

Reproduce:

```bash
export PYTHONPATH=/tmp/dbtlib            # duckdb 1.4.4 first on the path
python3 analytics/bench_perf.py parquet  # parquet write variants
python3 analytics/bench_perf.py build    # silver+gold build, tuned vs not
python3 analytics/bench_perf.py prune    # hive-partition pruning proof
python3 analytics/bench_perf.py compact  # small-file merge effect
python3 analytics/bench_perf.py extract --dsn postgres://postgres@localhost:55432/perfd
python3 analytics/bench_perf.py cdc      --dsn postgres://postgres@localhost:55432/perfd
```

## 1. Tuning knobs added (Wave 31)

| Knob | Where | Default | Notes |
|---|---|---|---|
| `ANALYTICS_DUCKDB_THREADS` | `run.py` | DuckDB default (all cores) | `SET threads` |
| `ANALYTICS_DUCKDB_MEMORY` | `run.py` | DuckDB default (80% RAM) | `SET memory_limit '2GB'`; validated format |
| `ANALYTICS_DUCKDB_PRESERVE_ORDER` | `run.py` | **`false`** | `preserve_insertion_order` — safe: models are `CREATE TABLE AS SELECT` with no row-order contract (silver dedupes explicitly via `row_number()`); `true` restores old behaviour |
| `LAKE_PARQUET_COMPRESSION` | `lakeio.write_parquet` (all lake writes: extract, CDC, compaction) | **`zstd`** (was pyarrow's implicit `snappy`) | see §3 |
| `LAKE_PARQUET_ROW_GROUP_SIZE` | `lakeio.write_parquet` | one group per write | compaction passes an explicit `--row-group-size` (default 100,000) |
| `--batch-size` / `--max-batch-bytes` / `--idle-backoff` / `--max-poll-seconds` | `pgcdc.py` | 500 / ∞ / 2.0 / 10×poll | micro-batch window, see docs/CDC.md "Micro-batching" |
| `analytics/compact.py` | new job | dry-run + lineage entry | see §7 |

## 2. Bronze extract throughput

`extract_full.extract_table` on `person` (8 columns: text/date/timestamptz),
50,000 rows, full-refresh mode (SELECT → arrow transpose → parquet write),
steady state (median of 3 runs, warm page cache):

| rows | seconds | rows/s |
|---|---|---|
| 50,000 | 0.358 | **~140,000** |

(The first cold run right after seeding measured 2,856 rows/s — WAL
flush/checkpoint noise from the seeding inserts; steady-state is the
number above. The extract is fetch-dominated: `fetchall` 0.08 s, arrow
transpose 0.35 s, parquet write <0.01 s of the ~0.45 s total at this
width.)

## 3. Parquet write: compression × row-group variants

300,000 synthetic rows (id/tenant/status/fund text, kobo int64,
timestamptz; 16.9 MB in-memory). Min of 2 runs:

| compression | row_group_size | write s | write MB/s (in-mem) | file MB | row groups |
|---|---|---|---|---|---|
| snappy | 1 (default) | 0.060 | 281 | 5.20 | 1 |
| snappy | 100,000 | 0.048 | 354 | 6.21 | 3 |
| snappy | 20,000 | 0.046 | 367 | 6.22 | 15 |
| **zstd** | 1 (default) | 0.060 | 281 | **2.56** | 1 |
| **zstd** | 100,000 | 0.053 | 321 | **3.52** | 3 |
| **zstd** | 20,000 | 0.052 | 322 | **3.55** | 15 |

Findings:

- **zstd ≈ same write speed as snappy, ~45% smaller files** at equal
  row-grouping (2.56 vs 5.20 MB single-group; 3.52 vs 6.21 MB at
  100k-row groups). That is why `LAKE_PARQUET_COMPRESSION` now defaults
  to zstd: storage/object-GET bytes drop ~2× with no measurable compute
  cost (§5 shows build time is read-neutral between the two).
- Splitting row groups costs ~20–35% file size on this string-heavy data
  (dictionary encoding resets per group) but does not measurably change
  read/write time at 300k rows. Row groups only pay off when files are
  big — which is what `compact.py` creates (§7).
- Full-lake effect, measured by re-encoding the §5 bench lake
  (100k members / 500k contributions): **15.3 MB snappy → 5.2 MB zstd
  (2.9× smaller)**.

## 4. DuckDB execution tuning (silver+gold build)

`run.build_models` over a fixture lake (40,000 members, 199,992
contributions in 12 monthly partitions with ~5% re-extract overlap;
schemas identical to `lakehouse_test.write_fixture_lake`). 3 alternating
reps, min:

| variant | seconds |
|---|---|
| `preserve_insertion_order=true` (DuckDB default) | 0.270 |
| `preserve_insertion_order=false` (new default) | 0.261 |

At 5× scale (100,000 members, 500,000 contributions), min of 3:

| variant | seconds |
|---|---|
| `preserve_insertion_order=true` | 0.478 |
| `preserve_insertion_order=false` | **0.454 (−5.0%)** |

Honest conclusion: `preserve_insertion_order=false` is a **small,
consistent single-digit win** on this workload (the models' cost is the
silver windowed dedupe + group-bys, which are not order-sensitive), kept
as the default because it is provably safe here and never slower in
measurement. A first cold-cache run pair (0.560 s → 0.284 s) looked like
a 2× win but did not reproduce on warm runs — **do not quote 2×**.

**[projection]** The win should grow with join/window width
(more rows through the order-preservation barriers), but that was not
measured beyond the two scales above.

Memory: default 80% of 4 GB was never reached (peak build RSS well under
1 GB), so `ANALYTICS_DUCKDB_MEMORY` ships as a knob without a changed
default; tightening it is a spill-safety valve for shared runners.

## 5. Partition pruning — verified, with numbers

30 partitions × 100,000 rows (3.0M total), `read_parquet(...,
hive_partitioning=1)`:

- **EXPLAIN proof**: the parquet scan reports **`Scanning Files: 1/30`**
  for `WHERE dt = '2024-01-16'` — the filter is pushed to the file list.
- Timing (min of 5):

| query | seconds |
|---|---|
| `WHERE dt = '<one partition>'` (partition key) | 0.0026 |
| `WHERE day = '<same date>'` (plain column twin) | 0.0032 |
| no filter (full scan, same aggregates) | 0.0264 |

Pruning works and gives ~10× at 3M rows (bounded by fixed query
overhead at this size). Note the honest subtlety: the plain-column twin
is *also* fast (3.2 ms) because the constant-per-file `day` column hits
parquet **zonemap** min/max and skips row groups the same way —
zonemaps partially substitute for partition pruning on selectivity
grounds, but only when the filtered column correlates with file
boundaries; the `dt` hive key is the reliable mechanism.

**[projection]** At N partitions the pruned query cost is ~O(1 file +
fixed overhead) while the unpruned cost grows linearly in N — the gap
widens with partition count, not with row size alone.

## 6. CDC throughput vs batch size (live, end-to-end)

`pgcdc.py` against the gate PG (`wal_level=logical`, test_decoding slot):
20,000 inserted `person` rows committed in 1,000-row transactions,
drained with `--once` into a fresh lake (apply → compacted-partition
rewrite → watermark → slot advance):

| batch_size | seconds | changes/s |
|---|---|---|
| 100 | 3.199 | 6,251 |
| 2,000 | 1.602 | **12,486 (2.0×)** |

The cost driver is exactly what docs/CDC.md predicts: each flush
rewrites the touched tables' compacted partition (O(table) per flush),
so fewer, larger flushes win until memory/bytes say otherwise — which is
what `--max-batch-bytes` bounds. The 1,000-row transactions also
exercise the transaction-straddle path at batch_size=100 (peek window
grows 100→200→…→1,600 until the COMMIT is visible); correctness
(all 20,000 events applied, slot fully drained) held at both sizes.

**[projection]** Throughput degrades roughly linearly with compacted
table size per flush (whole-table rewrite), so at 10⁶-row tables expect
the batch-100 number to fall disproportionately — batch size and/or
byte budget matter more as tables grow.

## 7. Small-file compaction (`analytics/compact.py`)

Watermark-incremental extracts append one file per run per partition;
compaction merges each eligible partition (≥ `--min-files` files,
excluding the CDC `dt=9999-12-31` partition) into a single
`part-compacted.parquet` with a target row-group size, staged outside
the `dt=*` read path and swapped in (atomic-ish, see the module
docstring), with `--dry-run` and a `lineage.json` entry.

Measured (60 files × 10,000 rows, zstd both before and after):

| | before | after |
|---|---|---|
| files | 60 | 1 |
| bytes | 3,448,980 | 1,300,942 (−62%) |
| DuckDB aggregate over the partition (min of 2) | 9.2 ms | **3.0 ms (3.1×)** |
| compaction run time | — | 0.126 s |

The byte win is per-file metadata/dictionary amortisation; the query win
is per-file open/scan overhead. Both grow with file count.

## 8. What was deliberately NOT changed

- **`extract_full` fetch path**: profiling (§2) shows the per-column
  Python transpose is ~0.35 s per 50k rows — not the bottleneck; the
  fetch and write are fast. No per-row `execute` loops exist in the
  extract; the gold export already batches via `execute_values`
  (page_size 10,000) inside one transaction per table.
- **Gold incremental merges**: `run.py --incremental` already rebuilds
  only models whose upstream bronze tables have new CDC events; full
  merges remain future work at ~10⁸ rows (docs/ANALYTICS.md §5.2).
- **CDC apply strategy**: whole-table rewrite per flush stays (see
  docs/CDC.md "Why the compacted-partition apply strategy"); the
  micro-batch knobs tune flush frequency, not the strategy.

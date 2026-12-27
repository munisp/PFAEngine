# PFAEngine — Hot-Path Benchmarks (Tranche 9, NFR perf)

Reproduce with:

```sh
go test -run='^$' -bench=. -benchtime=1x ./internal/ledger/... ./internal/recon/... ./internal/contribution/...
```

Benchmarks never run under plain `go test ./...` (Go runs benchmarks only
when `-bench` is passed), so they add zero time to CI/default test runs.

## Environment

- Go 1.23.4, linux/amd64, `-benchtime=1x` (smoke) and default benchtime (stable)
- CPU: AMD EPYC, 2 vCPU (GOMAXPROCS=2) — containerized CI sandbox
- Money is integer kobo (`internal/money.Kobo`, int64) — no floats anywhere
  on the measured paths.

## Results

### `-benchtime=1x` (as specified for this tranche)

| Benchmark | Fixture | ns/op |
|---|---|---|
| `BenchmarkPost-2` (internal/ledger) | post 1 entry onto a 1,000-entry ledger | 1,010 |
| `BenchmarkBalance-2` (internal/ledger) | balance projection over 1,000 entries | 12,960 |
| `BenchmarkTrialBalance-2` (internal/ledger) | full trial balance, 1,000 entries | 10,950 |
| `BenchmarkReplay-2` (internal/ledger) | deterministic replay, 1,000 entries (FR-306) | 11,020 |
| `BenchmarkReconcile10K-2` (internal/recon) | 10,000 schedule lines vs 10,000 receipts, 97% auto-match (BR-03 ≥95% asserted in-benchmark) | 8,587,798 |
| `BenchmarkParseCSV10K-2` (internal/contribution) | parse a 10,000-row employer CSV schedule (FR-203) | 4,312,334 |

### Default benchtime (stability check)

| Benchmark | Iterations | ns/op |
|---|---|---|
| `BenchmarkPost-2` | 1,000,000 | 1,106 |
| `BenchmarkBalance-2` | 258,052 | 4,615 |
| `BenchmarkTrialBalance-2` | 119,775 | 9,462 |
| `BenchmarkReplay-2` | 130,346 | 9,237 |
| `BenchmarkReconcile10K-2` | 170 | 6,955,894 |
| `BenchmarkParseCSV10K-2` | 380 | 3,191,953 |

## Reading the numbers

- A ledger post is ~1.1 µs — dominated by mutex + balance validation; the
  journal append itself is O(1).
- Balance/trial-balance/replay are linear scans over the in-memory journal
  (~9–13 µs per 1,000 entries); the Rust hot-path mirror in `ledger-core/`
  exists for when journals outgrow this.
- Reconciliation of a 10k×10k file completes in ~7 ms because receipts are
  bucketed by `PIN|amount` for O(1) exact-match lookup (the amount-mismatch
  fallback scan only runs for the ≤5% exception lines).
- CSV ingestion parses 10k rows in ~3.2 ms (~320 ns/row) including the
  8%/10% statutory split per line.

---

## Wave 31 — ledger hot-path optimization pass (this sandbox)

Environment: Go 1.23.4, linux/amd64, 2 vCPU container; PostgreSQL 15
(own instance, `fsync=off`/`synchronous_commit=off` unless noted — the
sandbox disk is fast, so treat absolute DB numbers as best-case; the
batched-vs-unbatched RATIO is the durable signal); TigerBeetle 0.17.0
single-node dev cluster. `-benchtime=300ms`, `-count=2` (best of two shown).

### In-memory engine (`internal/ledger`) — before/after

The Wave 31 change keeps an incremental debit-normal movement projection
(`net` map, maintained on every journal append — Post and Restore) and an
O(1) reference index (`refs`, exposed as `HasReference`). Balance became
O(1); TrialBalance/Replay O(accounts). Values are exactly what a full
journal replay computes (equivalence locked by
`TestBalanceProjectionMatchesReplay` / `TestRestoreKeepsProjectionsCurrent`;
same change mirrored in `ledger-core` Rust, `cargo test` 5/5).

| Benchmark | Fixture | Before (ns/op) | After (ns/op) | Speedup |
|---|---|---|---|---|
| `BenchmarkPost-2` | post onto 1,000-entry ledger | 977–1,368 | 991 | ≈1× (unchanged hot path) |
| `BenchmarkBalance-2` | balance over 1,000 entries | 4,605 | 19.5 | **~236×** |
| `BenchmarkTrialBalance-2` | trial balance, 1,000 entries | 9,679 | 154 | **~63×** |
| `BenchmarkReplay-2` | replay, 1,000 entries (FR-306) | 9,589 | 154 | **~62×** |

### Dual-backend write path (`internal/ledgerswitch`) — before/after

`DualBackend.Post` used to copy and linearly scan the whole shadow
journal per post to dedupe by reference (`Entries()` snapshot + loop) —
O(journal) per write and a full slice copy per call. It now uses the
engine's O(1) `HasReference` index; a dedicated test proves refs merged
by cross-engine `Restore` still dedupe.

| Benchmark | Before | After | Speedup |
|---|---|---|---|
| `BenchmarkDualPost/preload-1000-2` | 341,379 ns/op | ~2,114 ns/op | **~160×** |
| `BenchmarkDualPost/preload-10000-2` | 661,080 ns/op | ~1,894 ns/op | **~349×** (now O(1), no longer scales with journal size) |

### TigerBeetle engine client path (`internal/tbledger`)

Hermetic (recording `FakeClient`, v0.17.0 result-code semantics):

| Benchmark | Shape | ns/op |
|---|---|---|
| `BenchmarkEnginePost-2` | 2-leg entry (validation + deterministic ID hashing + linked `CreateTransfers`) | 2,319–3,066 |
| `BenchmarkEnginePostWide-2` | 1 debit : 8 credits → 9-leg linked chain | 12,861–15,057 |

New guard: a journal entry whose debit→credit pairing exceeds the
v0.17.0 per-request event bound (`MaxBatchTransfers = 8189`, the wire
limit live-found earlier) is rejected client-side with a clear
split-the-entry error instead of burning a cluster round-trip on an
unprocessable `TooMuchData` request (`TestPostRejectsOversizedBatch`).
Idempotent replay semantics (deterministic transfer IDs →
`TransferExists` → `ErrDuplicateRef`) are unchanged.

### Live TigerBeetle 0.17.0 (single-node dev cluster, this sandbox)

1-minute soak via `cmd/tbsoak` (8 workers, 128 accounts, mixed entry
shapes, dual-written to the shadow journal, parity tick every 25 s —
the soak serializes the dual write, so this is the engine-path rate,
not raw cluster capacity):

- **PASS** — 56,294 entries / 73,171 transfers in 61 s
  (**~928 entries/s**, ~1,200 transfers/s), **0 write errors**, parity
  `match` at every tick, final full-cluster balance sweep of all 152
  accounts matched the shadow projection exactly.

Raw `CreateTransfers` throughput vs batch size (one client goroutine,
4 s per size, fresh cluster): batching is the whole game —

| Batch size | transfers/s | ms/batch |
|---|---|---|
| 1 | 610 | 1.64 |
| 64 | 19,036 | 3.36 |
| 1,024 | 94,366 | 10.85 |
| **8,189** (max) | **210,769** | 38.84 |

That is ~345× from single-transfer calls to full batches on 2 vCPUs.
The current engine posts one linked chain per journal entry (typically
1–3 transfers per request); the multi-hundred-k transfers/s headroom is
available as soon as entries are grouped into larger batches (future
work — see "Residual bottlenecks").

### Live Postgres write-through (this sandbox)

Per-entry shape = production `store.LedgerRepo.SaveEntry`: one tx per
entry, `set_config` tenant pinning, 1 INSERT for the entry + 1 INSERT
per posting. Batched shape = one tx per 100 entries with multi-row
INSERTs (3,000 entries per run):

| Shape | synchronous_commit=off | =on |
|---|---|---|
| Unbatched (current `SaveEntry`) | 2,490 entries/s (402 µs/entry) | 2,768 entries/s (361 µs/entry) |
| Batched ×100 (multi-row INSERT) | 28,145 entries/s (36 µs/entry) | 27,807 entries/s (36 µs/entry) |

~**10–11×** from batching alone. End-to-end through the engine
(`BenchmarkPostWriteThroughLive`, `Ledger.Post` → `SaveEntry` on a fresh
WORM database): **2,332 entries/s, 429 µs/op** — the engine holds its
journal mutex across the synchronous PG round-trip, so a single engine
instance is capped at roughly the unbatched DB rate regardless of cores.

### Connection pooling helper (`internal/store/pool.go`)

`PoolConfigFromEnv` / `ApplyPoolFromEnv` tune the database/sql pool via
`PFA_PG_POOL_MAX` (default 25), `PFA_PG_POOL_MIN` (5, clamped ≤ max),
`PFA_PG_MAX_CONN_LIFETIME` (5m), `PFA_PG_MAX_CONN_IDLE_TIME` (0 =
unlimited). Defaults exactly match the historical `store.Open` settings,
so adoption is behavior-neutral; invalid values are fail-closed errors.
Deliberately NOT wired into `store.Open` — adoption is the store owner's
call (helper + tests only, `internal/store/pool_test.go`).

### Residual bottlenecks (honest)

1. **`Ledger.Post` holds the journal mutex across the synchronous
   `SaveEntry` PG round-trip** (needs ID-collision retry ordering), so
   one engine ≈ one DB connection of throughput (~2.3–2.8k entries/s).
   The fix is a batched/group-committed write-through (queue N entries,
   one multi-row tx) — measured headroom above.
2. **`SaveEntry` INSERTs postings one row at a time** (2 round-trips per
   typical entry); multi-row INSERT is ~free inside the same tx.
3. **TB engine submits one linked chain per journal entry**; batching
   multiple entries per `CreateTransfers` request is the path from
   ~930 entries/s (engine path) toward the measured ~210k transfers/s
   cluster capability, at the cost of group-commit semantics.
4. `Entries()` returns a full copy of the journal per call — fine at
   current sizes, O(n) each call; watch call sites that poll it.
5. Rust `ledger-core` mirror received the same O(1) projection
   (`cargo test` 5/5); no Rust benches wired (no criterion dependency).

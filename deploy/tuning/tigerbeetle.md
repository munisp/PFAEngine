# TigerBeetle ops profile (Wave 17, deploy/tuning/)

TigerBeetle is the candidate scale-out ledger behind this repo's AC-05
gate. Until every AC-05 capability passes with evidence
(`internal/tbgate`), Postgres remains the authoritative journal. This
note is the ops profile we hold the TB deployment to.

## Cluster shape

- **3-node replication** (VSR consensus). One primary, two replicas;
  survives the loss of any single node with no data loss.
- Data file on local NVMe with direct IO; never on network filesystems
  or anything that can reorder/replay writes underneath it.
- Client connects to all three replicas (`--addresses`); failover is
  client-transparent after view change.

## Throughput mechanics (why TB is the million-TPS anchor)

- **Client request batching**: a single request carries up to
  **8,189 transfers** (TigerBeetle's protocol max batch). The Go client
  batches automatically; never issue one transfer per request on the
  hot path — batch size, not per-transfer latency, is the lever.
- **Pipelining**: the client keeps multiple requests in flight so the
  cluster never idles between batches; combined with batching this is
  where the 5-6 orders of magnitude over naive round-trips come from.
- **Deterministic, allocation-free hot path**: TB is purpose-built as a
  debit/credit engine (no general SQL, no query planner, no row locks).
  TigerBeetle's published benchmarks report **>900,000 transfers/sec**
  (TigerBeetle newsletter, September 2026) versus roughly **~7,000
  transfers/sec** for relational stored-procedure ledger
  implementations — the architectural gap, not hardware, is the story.
- **Industry validation**: the Mojaloop Foundation is officially
  migrating its central ledger (historically on MySQL) to TigerBeetle
  — implementation phase 2026, with a preview release coming. Postgres
  is **not** the migration target. See docs/INFRA-TUNING.md.

## Data-file backup discipline

- TB data files are copyable **only when the node is stopped or the
  file is quiesced via the client's snapshot/checkpoint mechanism** —
  never `cp` a live data file; a torn copy restores as corruption.
- Drill: stop one replica → copy data file → restore to scratch node →
  verify checksums and replay → rejoin. This drill is the evidence for
  the AC-05 `backup-restore-drill` capability.
- Ship the off-box copy to object storage (repo convention:
  docs/OBJECT-STORAGE.md / docs/DR.md); keep at least one generation
  per day for the retention window.

## Alignment with AC-05 (internal/tbgate)

Adoption is gated on all six capabilities passing **with evidence**
(`tbgate.Assess` rejects absent/failed/unevidenced entries):

1. `replication-3node` — the 3-node cluster above, run continuously.
2. `failover-drill` — kill the primary, prove client-transparent
   recovery and zero acknowledged-write loss.
3. `backup-restore-drill` — the drill in the previous section.
4. `soak-test-72h` — 72h sustained load at production-shaped mix.
5. `dual-control-export` — exports/statements require two-operator
   sign-off (PenCom dual-control), demonstrably enforced.
6. `ledger-replay-parity` — byte-effect parity between the Go ledger
   journal and TB replay (`tbgate.LedgerParity`, compares ordered
   debit/credit entries; any divergence fails adoption).

Until all six pass, TB runs shadow-only and the Postgres journal —
with the tuning in `deploy/tuning/postgresql.conf` — remains the
system of record.

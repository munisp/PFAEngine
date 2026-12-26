# PFAEngine — PostgreSQL HA Live Drill + Tuning Validation

Wave-HA verification track. Live exercise of streaming replication, failover,
and the Wave 17 tuning profile (`deploy/tuning/postgresql.conf`) against real
PostgreSQL 15 servers. **All commands and outputs below are real transcripts
from the drill** (timestamps 2026-12-27, sandbox host).

---

## 1. Environment

| Component | Version / Value |
|---|---|
| PostgreSQL | 15.18 (Debian 15.18-0+deb12u1), `/tmp/pgsys/usr/lib/postgresql/15/bin` |
| pgbench / pg_basebackup / pg_ctl | 15.18 (same install) |
| Go driver | Go 1.23.4 + `github.com/lib/pq v1.10.9` (driver already in `go.mod`) |
| Sandbox host | ~3.8 GB RAM, `/dev/shm` = 2 GB tmpfs, single machine |
| Primary | `/tmp/pg-primary`, port **55432**, socket `/tmp/pgsock` |
| Replica  | `/tmp/pg-replica`, port **55433**, socket `/tmp/pgsock` |

> **Sizing caveat.** The tuning file targets a 32 GB / 8 vCPU node
> (`shared_buffers = 8GB`). On this sandbox the file **cannot be applied
> verbatim** — the first start attempt failed with
> `FATAL: could not map anonymous shared memory: Cannot allocate memory
> (request 8817500160 bytes)`. That is an environment mismatch, not a config
> bug. All validation below therefore applies the file as an `include` and
> overrides the memory-shaped settings *after* it (PostgreSQL include
> semantics: last assignment wins):
> `shared_buffers=256MB, max_connections=100, max_wal_size=1GB,
> min_wal_size=80MB, wal_keep_size=256MB, maintenance_work_mem=128MB`.

---

## 2. Tuning-file validation (live)

Method: `initdb` a scratch cluster, append
`include = '/mnt/agents/output/PFAEngine/deploy/tuning/postgresql.conf'` to its
`postgresql.conf`, start the server, inspect the log and `pg_settings`, then
`pg_ctl reload`.

**Result: all 30+ settings in the file are valid on PostgreSQL 15.18. Zero
invalid/rejected keys, zero `pending_restart` surprises, reload clean.**

Verified applied values (via `SHOW` / `pg_settings`):

```
wal_level = replica            full_page_writes = on      synchronous_commit = on
wal_compression = pglz         checkpoint_timeout = 900s  checkpoint_completion_target = 0.9
work_mem = 16384 kB            autovacuum_naptime = 15s   autovacuum_vacuum_scale_factor = 0.05
autovacuum_analyze_scale_factor = 0.02   autovacuum_vacuum_cost_delay = 2ms
autovacuum_vacuum_cost_limit = 1000      vacuum_freeze_min_age = 50000000
max_worker_processes = 16      max_parallel_workers = 8   max_parallel_workers_per_gather = 2
max_parallel_maintenance_workers = 2     bgwriter_delay = 50ms
bgwriter_lru_maxpages = 400    bgwriter_lru_multiplier = 2
superuser_reserved_connections = 10      idle_in_transaction_session_timeout = 300000
log_min_duration_statement = 500ms       log_checkpoints = on
log_lock_waits = on            log_temp_files = 0         log_autovacuum_min_duration = 250ms
```

Notes:

- `wal_compression = on` is accepted and reported by PG15 as `pglz` (the
  default compression method) — expected enum mapping, not a bug.
- `log_temp_files = 0` means *log all* temp files (0 = log everything ≥ 0 kB);
  matches the file's observability intent.
- The file ships no replication-sender GUCs (`max_wal_senders`,
  `max_replication_slots`, `hot_standby`) even though it assumes "single
  primary + async replica(s)". PG15 defaults (`max_wal_senders=10`,
  `hot_standby=on`) are sufficient, so this is a documentation gap, not a bug
  — see §9.

**Config bugs found: none. `deploy/tuning/postgresql.conf` is unchanged.**

---

## 3. Primary + streaming replica setup

Transcript (abridged):

```bash
initdb -D /tmp/pg-primary -U postgres --auth=trust -E UTF8
# postgresql.conf: include tuning file + sandbox overrides +
#   port=55432, max_wal_senders=10, max_replication_slots=4, hot_standby=on
# pg_hba.conf: host replication all 127.0.0.1/32 trust
pg_ctl -D /tmp/pg-primary start
psql -c "CREATE ROLE repl LOGIN REPLICATION PASSWORD 'repl';"
pg_basebackup -h /tmp/pgsock -p 55432 -U repl -D /tmp/pg-replica -R -X stream -c fast
# replica postgresql.conf: port=55433 + sandbox overrides + hot_standby=on
pg_ctl -D /tmp/pg-replica start
```

`pg_stat_replication` on the primary after replica start:

```
pid  | usename | application_name | state     | sync_state
1552 | repl    | walreceiver      | streaming | async
```

### Migrations

Applied `db/migrations/0001–0041` (sorted) to database `pfa` on the primary
with `psql -v ON_ERROR_STOP=1`, skipping `0010_postgis.sql` per track
instructions:

```
applied=39 failed=0            # 40 files, 0010 skipped, no 0015 exists
tables on primary: 85          tables on replica: 85   (schema replicated)
```

---

## 4. Live replication verification

A Go driver (`lib/pq`) wrote platform-shaped data through the real FK chain on
the primary (`employer → contribution_schedule → member → contribution`), then
polled the replica:

```
PRIMARY: committed member mem-1798307931 + contribution ctb-1798307931
REPLICA: contribution visible after 5ms
primary LSN=0/3458658 replica replay LSN=0/3458658
pg_stat_replication replay lag: 0 bytes
```

### synchronous_commit semantics (file vs. live)

The tuning file mandates `synchronous_commit = on` globally and forbids
`off`/`local` for ledger writes. Live checks:

- Global setting on the tuned primary: `SHOW synchronous_commit` → `on`.
- With `synchronous_commit=on`: after `COMMIT`,
  `pg_current_wal_flush_lsn()` (0/3458800) had advanced past the insert LSN
  (0/3458690) — the commit waited for the WAL flush, as documented.
- With `SET synchronous_commit=off` in a session, commits returned
  successfully; on this idle single-host box the WAL writer caught up within
  milliseconds, so the durability *window* (up to ~3× `wal_writer_delay`)
  was not directly observable — honest note: the hazard of `off` is real
  (committed-then-lost on OS crash) but invisible at this latency.
- The setting is session-overridable (`SET synchronous_commit=local` works;
  the global stays `on`). The file's escape hatch — per-transaction opt-out
  with the caller opting in — is technically possible today with zero code
  changes, which is exactly why the file bans a global default change.

---

## 5. Failover drill

### Drill A — crash recovery (SIGKILL primary, restart)

1. Probe A: `INSERT ... 'rpo-sync-on'` committed with default `sync=on`
   (client saw `COMMIT`); primary LSN at that moment `0/3458B28`.
2. `kill -9 <postmaster pid>` (PID read from `postmaster.pid`).
3. Restart with `pg_ctl start`. Recovery transcript:

```
LOG:  database system was not properly shut down; automatic recovery in progress
LOG:  redo starts at 0/2000028
LOG:  invalid record length at 0/3458B60: wanted 24, got 0
LOG:  redo done at 0/3458B28
```

Redo finished at **exactly** the LSN captured after the acknowledged commit —
`full_page_writes=on` + `fsync=on` (the file's never-tune section) gave
zero data loss across an unkillable crash. Replica re-attached
(`state=streaming, sync_state=async, lag=0`) and the probe row was present.

### Drill B — failover: kill primary, promote replica, cut over

1. Go probe loop: autocommit `INSERT 'rpo-c-N'` rows at ~1 ms intervals with
   default `synchronous_commit=on`; every client-acknowledged commit logged.
2. `kill -9` the primary postmaster after ~2 s.
   **1446 commits were acknowledged to the client** before the connection
   died (`connection refused`).
3. Replica state before promotion: `receive_lsn = replay_lsn = 0/34E5AC8`,
   and `max(rpo-c-N) present = 1446` — **every acknowledged commit had
   already streamed**. Promote:

```bash
pg_ctl -D /tmp/pg-replica promote     # "server promoted"
```

4. Post-promotion: `pg_is_in_recovery() = false`, `00000002.history` exists
   in `pg_wal` — clean switch to **timeline 2**.
5. The Go driver, repointed at `:55433` (the *only* DSN change a service
   needs), wrote and read back:

```
PROMOTED INSTANCE: wrote postfailover-1; read back contributions=1451 total_gross_kobo=1003449
```

### RPO / RTO observed

| Metric | Observed | Caveat |
|---|---|---|
| **RPO** | **0 committed transactions lost** (1446/1446 present) | Async replication admits RPO > 0 in general: had the replica lagged (network delay, load), the tail of acknowledged commits would have been lost. Streaming kept up on a same-host drill with 0-byte lag. |
| **RTO** | `pg_ctl promote` ≈ 1 s; ~12.7 s wall-clock kill→accepting-writes including manual operator steps | No automated failover manager exists; a human (or external orchestrator) ran the promote. Detection + decision time is not automated anywhere in this repo. |

### Cutover steps (as executed — manual runbook)

1. Confirm primary is truly down (`pg_isready` → no response).
2. On replica: check `pg_last_wal_receive_lsn()` / `pg_last_wal_replay_lsn()`
   are equal (all received WAL replayed).
3. `pg_ctl -D <replica> promote` → timeline increments.
4. Repoint service `DATABASE_URL` at the promoted host:port; repoint
   `READ_DATABASE_URL` (where set, see §6) at the demoted old primary once
   it has been rewound and caught up (§5 step 6, §8).
5. Smoke write + read back.
6. Old primary rejoin **not exercised in the drill**: after promotion the old
   primary is on a diverged timeline; rejoining it requires `pg_rewind` or a
   fresh `pg_basebackup`. **Enabled in Wave 28** (§9 item 4): the tuning file now
   ships `wal_log_hints = on`, which is what `pg_rewind` needs (the
   alternative is initdb `--data-checksums`). New primaries booted with the
   tuned profile can be rewound; clusters already initialized without
   checksums pick this up at their next restart with the file included.

---

## 6. Read-replica routing — `READ_DATABASE_URL` (built in Wave 28)

Wave 27 finding (kept for the record): grep of `cmd/`, `internal/`,
`member-svc/` for `READ_DATABASE_URL`, read DSN, or replica routing found
**no service supported a separate read DSN** — every service took a single
`DATABASE_URL` and degraded to in-memory when unset. ("replica" hits in
`cmd/scheduler/` are advisory-lock leader election between *application*
replicas, not PostgreSQL read routing; `internal/audit`'s
`session_replication_role='replica'` is a trigger-bypass for superuser
maintenance, unrelated.)

**Wave 28 closed this** with a deliberately narrow, fallback-safe seam:

- **Helper** — `appx.ReadDSN()` (internal/appx/appx.go) returns
  `READ_DATABASE_URL` when set, else `DATABASE_URL`. Unset on both sides =>
  in-memory dev posture, unchanged. An explicitly empty `READ_DATABASE_URL`
  falls back to the primary (same convention as `appx.Env`).
- **Wired only into read-only, replication-lag-tolerant paths**, each with a
  LAG CAVEAT comment at the wiring point:
  - `cmd/analytics-svc` — the whole service is read-only `SELECT`s against
    the CDC-populated `analytics` marts; it now resolves `appx.ReadDSN()`.
    Analytics consumers are freshness-tolerant by contract
    (`/v1/analytics/cdc-status` already surfaces pipeline lag).
  - `cmd/audit` — when `READ_DATABASE_URL` is set a second pool is opened
    and attached via `audit.Store.AttachReadRepo`. Only the read-only paths
    use it: `VerifyDB` (POST /v1/audit/verify, nightly chain verification),
    `Export` (POST /v1/audit/export, dual-control inspection read) and the
    reindex chain snapshot (POST /v1/audit/reindex read side — idempotent by
    event id, so a snapshot trailing the primary is safe).
- **Explicitly NOT wired** (kept on `DATABASE_URL` / the primary repo):
  the WORM chain write-through (`Append`), the projection fast-forward
  (`Restore`/`refreshLocked` — the search fallback; read-your-own-write),
  money paths, ledger parity, authn/session, and every service whose DB use
  is write-path or readiness-only (`statement-svc`/`reporting-svc` pools
  feed only `/readyz`, so routing them to a replica would be cosmetic and
  was deliberately not done).
- **Live routing proof** — `internal/store/read_replica_routing_test.go`,
  gated on `TEST_DATABASE_URL` + `TEST_READ_DATABASE_URL`: two Postgres
  instances with distinct seeded chains; Export/VerifyDB answer from the
  replica DSN while Append and the projection stay on the primary. (A plain
  second instance proves routing; real streaming mechanics are §3–§5.)

Operational note: repoint `READ_DATABASE_URL` together with `DATABASE_URL`
in the cutover runbook (§5 step 4) — after a promotion the old primary
(demoted to replica via `pg_rewind`, §8) becomes the read DSN target.

---

## 7. pgbench — tuned vs. stock defaults

`pgbench -i -s 10` (~150 MB), then `pgbench -c 8 -j 4 -T 30` on the promoted
(tuned-include) instance, versus the same instance restarted with the include
removed (pure PG15 defaults):

| Run | Config | TPS | Avg latency |
|---|---|---|---|
| 1 | tuned (include active, sandbox overrides) | 7674 | 1.042 ms |
| 2 | **stock PG15 defaults** | 8020 | 0.998 ms |
| 3 | tuned (repeat) | 7520 | 1.064 ms |

Honest interpretation:

- **The tuned profile is ~4–6 % slower here**, not faster. On a 3.8 GB
  container the scale-10 working set is fully cached at either
  `shared_buffers` size, so the file's memory anchors are inert; the small
  delta is consistent with `wal_compression=on` CPU cost plus extra logging
  (`log_checkpoints`, `log_autovacuum_min_duration`, `log_lock_waits`) — and
  is within plausible run-to-run variance. These numbers say **nothing**
  about the file's target 32 GB/NVMe node.
- **Checkpoint anchor not observable in 30 s runs**: the file's
  `checkpoint_timeout=15min` never elapsed; both configs ran with
  `max_wal_size=1GB` (default = tuned sandbox override), so checkpoint
  pacing was identical. A multi-hour soak would be needed to differentiate.
- **Autovacuum anchors not observable** in a 30 s run — stated honestly; the
  per-table `ALTER TABLE ... SET (autovacuum_...)` guidance in the file
  comments was *not* applied (it is deliberately not a shipped migration).
- The never-tune correctness anchors (`synchronous_commit=on`,
  `full_page_writes=on`, `fsync=on`) were validated functionally (§4, §5)
  rather than by TPS — per the file, TPS gains from disabling them are
  meaningless for a regulated ledger.

---

## 8. Failover manager — recommendation (documentation only)

Wave 27 baseline: **manual RTO ≈ 12.7 s** wall-clock kill→accepting-writes
with an operator standing by (§5). `pg_ctl promote` itself was ≈ 1 s; the
rest was human detection and decision. In production, detection and fencing
must not be human.

**Recommendation: adopt Patroni** (ZooKeeper/etcd/Consul DCS-backed; the
repo's deploy stack already runs etcd-compatible infrastructure patterns)
for automated primary failover:

- **Detection + promotion**: Patroni's DCS lease automates the
  kill→promote path the drill did by hand; typical automated RTO is in the
  same seconds range as our manual *promote* step, without the operator.
- **Old-primary rejoin**: Patroni rejoins the demoted primary via
  `pg_rewind` automatically — which is exactly why the tuning file now
  ships `wal_log_hints = on` (§5 step 6). This pair (Patroni +
  `wal_log_hints`) closes the rewind-rejoin gap end to end.
- **Client routing**: services keep single DSNs; put HAProxy/pgbouncer in
  front of Patroni's REST-driven endpoints (the tuning file already assumes
  pgbouncer), and map `READ_DATABASE_URL` (§6) at the replica pool.
- **Alternative**: `repmgr` is a lighter-weight option (no DCS, uses its
  own witness + `repmgrd`), acceptable for a two-node deployment but
  weaker under network partitions (no distributed consensus). stolon and
  PgPool-II were considered; Patroni's DCS fencing and wide operational
  track record make it the safer default for a PenCom-regulated ledger.

**Honest status: NOT run in this environment.** No Patroni/repmgr cluster
was booted, configured, or failover-tested here; this section is a
design/operations recommendation only. The numbers above it (12.7 s
manual RTO, 0 RPO observed) remain the only measured baselines. Until a
failover manager is adopted and drilled, RTO in production stays
operator-bound.

---

## 9. Gaps and follow-ups (honest list)

1. **Single-host replication ≠ multi-AZ.** Primary and replica shared one
   kernel, one disk, one failure domain. Cross-host/AZ streaming, latency,
   and partition behavior are untested.
2. **Async replication only.** `sync_state=async`; no
   `synchronous_standby_names` configured, so RPO > 0 is possible under lag
   even though this drill observed 0. Enabling a synchronous standby is a
   latency-vs-durability product decision; the tuning file's
   `synchronous_commit=on` governs *local* flush only, not replica ack.
3. **No automated failover manager.** Promotion was manual `pg_ctl promote`.
   There is no Patroni/repmgr/stolon/PgPool config anywhere in the repo;
   detection and fencing are human. RTO in production is therefore
   operator-bound. Recommendation documented in §8 (Patroni; not run here).
4. ~~**Old-primary rejoin.**~~ **Closed in Wave 28**: the tuning file now
   ships `wal_log_hints = on` (validated on PG 15.18 — clean boot, reload,
   no pending_restart), so `pg_rewind` rejoin of the diverged old primary
   is enabled for clusters running the tuned profile. The rewind itself
   was not exercised live; a rewind drill remains queued.
5. ~~**No read-replica routing in any service.**~~ **Closed in Wave 28**:
   `READ_DATABASE_URL` seam built and live-tested (§6). Remaining queue
   item: pgbouncer read/write virtual pools so services without the seam
   can still scale reads.
6. **No connection pooler in the drill.** The tuning file assumes pgbouncer
   (transaction pooling) in front; this drill connected directly.
7. **Tuning file is not portable to small hosts verbatim** — it assumes its
   documented 32 GB target; on smaller hosts the memory-shaped settings must
   be overridden after the include (as done here). Documented, not a bug.
8. **`max_wal_senders`/replication-slot GUCs absent from the tuning file**
   (defaults suffice); the file's "async replica(s)" assumption would be
   clearer with an explicit note. Cosmetic.
9. **PostGIS migration skipped** (`0010_postgis.sql`) per track instruction;
   geo behavior untested under replication.
10. **pgbench deltas within variance on this sandbox**; no soak test. Treat
    TPS numbers as a smoke check that the tuned config runs correctly, not as
    a performance endorsement.

---

## 10. Artifacts

- Clusters: `/tmp/pg-primary` (55432), `/tmp/pg-replica` (55433, promoted to
  primary on timeline 2).
- Validation cluster used in §2: `/tmp/pg-validate` (stopped after checks).
- Go drivers used for §4–§6: `/tmp/pgdrill/` (throwaway; not part of the
  repo).
- Repo changes from the Wave 27 track: **`docs/PG-HA.md` (this file)
  only.** No code or config changes were required — the tuning file
  validated clean.
- Wave 28 validation cluster: `/tmp/pgval` (port 55440, throwaway) booted
  with the tuned profile incl. `wal_log_hints` + last-wins memory
  overrides — clean start, clean reload, `wal_log_hints = on` applied, no
  `pending_restart`; stopped after checks.
- Wave 28 repo changes (read routing + rewind enablement):
  - `internal/appx/appx.go` — `ReadDSN()` helper (+ `appx_test.go`).
  - `internal/audit/{audit,persist,reindex}.go` — `AttachReadRepo` seam
    (VerifyDB / Export / reindex snapshot reads only).
  - `cmd/audit/main.go` — second pool on `READ_DATABASE_URL`.
  - `cmd/analytics-svc/main.go` — resolves `appx.ReadDSN()` (service is
    read-only).
  - `internal/audit/readrepo_test.go`,
    `internal/store/read_replica_routing_test.go` — unit + live routing
    proof (two PG instances).
  - `deploy/tuning/postgresql.conf` — `wal_log_hints = on` (§9 item 4).

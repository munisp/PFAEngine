# INFRA-TUNING — component scorecard, tuning applied, and the million-TPS roadmap

> **Status note (Wave 28):** this is the **Wave 17** infrastructure
> scorecard, preserved as history. Several scores and "not present"
> verdicts below have moved on (APISIX adopted and live-tested, Permify
> enforce-staged, Keycloak live-verified, open-appsec wired with a real
> policy, TigerBeetle 5/6 AC-05 capabilities drilled, OpenSearch live +
> reindex). The current scorecard is
> [docs/PRODUCTION-READINESS.md](PRODUCTION-READINESS.md).

Wave 17 infrastructure review. Each component gets a robustness /
integration score (X/10, judged against this repo's actual wiring), the
tuning applied (files under `deploy/tuning/`), and a verdict. No
secrets anywhere; every config file carries its own assumptions header.

Scores are about *fit and integration maturity in this platform*, not
absolute product quality.

---

## Scorecard

### Postgres — 9/10
**Evidence:** the authoritative WORM journal (`db/migrations/0013`,
`0017`) with monotonic replay (`ledger_entry.seq`), reversal-only
corrections, and CDC out (docs/CDC.md).
**Tuning:** `deploy/tuning/postgresql.conf` — memory, WAL, autovacuum
for high-churn tables, pgbouncer connection pooling, slow-query
logging, monthly RANGE partitioning recommendation for `ledger_entry`
with detach-partition archival.
**Verdict:** keep as system of record; correct-by-construction for
money. Known near-term bottleneck (single-writer) — see roadmap.

### TigerBeetle — 7/10 (as integrated today)
**Evidence:** purpose-built debit/credit engine adopted behind the AC-05
ops gate (`internal/tbgate`, six capabilities); runs shadow-only until
every capability passes with evidence.
**Tuning:** `deploy/tuning/tigerbeetle.md` — 3-node replication,
batching (≤8,189 transfers/request) + pipelining, backup discipline,
AC-05 capability mapping.
**Verdict:** the scale-out answer for the ledger hot path; published
>900K transfers/sec (TigerBeetle newsletter, Sep 2026) is the ceiling
anchor. Do not shortcut the gate.

### Kafka — 8/10
**Evidence:** the AR-01 event backbone — every canonical topic in
`internal/events` maps 1:1; producer in `internal/stream/kafka.go`
(keyed Hash partitioner, acks=all); Debezium CDC rides the same
backbone.
**Tuning:** `deploy/tuning/kafka.properties` (broker) + Wave-17
producer tuning in `internal/stream/kafka.go` (batch 100/10ms, lz4,
acks=all, env-overridable `KAFKA_PRODUCER_BATCH_SIZE` /
`KAFKA_PRODUCER_BATCH_TIMEOUT_MS` / `KAFKA_PRODUCER_REQUIRED_ACKS`).
**Verdict:** keep; correct durability posture (min.insync.replicas=2,
unclean elections off, 90d retention for audit replay).

### Redis / FalkorDB — 7/10
**Evidence:** cache + graph-adjacency tier (`falkordb` service in
deploy/docker-compose.yml); explicitly off the money path.
**Tuning:** `deploy/tuning/redis.conf` — maxmemory + allkeys-lru, AOF
everysec for session-ish data, hz/tcp-backlog, FalkorDB module version
compatibility note.
**Verdict:** keep as disposable cache; never let it become
authoritative.

### OpenSearch — 7/10
**Evidence:** audit/log search service in compose; off the money path.
**Tuning:** `deploy/tuning/opensearch.yml` + `opensearch-jvm.options` —
heap 50% RAM capped at 32G, single-node dev vs zen prod, 30s refresh
for log/audit indices, shard sizing rules of thumb.
**Live:** verified end-to-end against 2.19.1 (audit-svc write-through +
`GET /v1/audit/search`, tuning keys boot-checked) — docs/OPENSEARCH-LIVE.md.
**Verdict:** keep for observability/audit search; do not put business
queries on it.

### Temporal — 8/10
**Evidence:** orchestrates long-running workflows
(docs/SCHEDULER-WORKFLOWS.md); Postgres-backed persistence, never holds
money state.
**Tuning:** `deploy/tuning/temporal-dynamicconfig.yaml` — conservative
matching/history throughput, persistence QPS guardrails (backpressure
over queueing), 30d retention.
**Verdict:** keep; scale workers before raising dispatch rates.

### Lakehouse — 7/10
**Evidence:** analytics plane (`analytics/`, docs/ANALYTICS.md,
docs/CDC.md) fed by Debezium → Kafka → bronze parquet; read-only,
analytics roles get their own `work_mem` (see postgresql.conf).
**Tuning:** covered by Kafka retention + PG per-role settings; detach-
partition archival from `ledger_entry` lands here.
**Verdict:** keep; it is how OLTP stays OLTP.

### Caddy (adopted edge) — 8/10
**Evidence:** adopted as the platform edge — see docs/CADDY.md.
**Verdict:** adopted. APISIX remains optional later *behind* Caddy if
its plugin ecosystem is ever needed; do not run two edges.

### Keycloak — 8/10
**Evidence:** OIDC provider for member/staff auth (`db/migrations/0012`,
`0019` link member auth); standard, boring, correct.
**Tuning:** operational only — externalize the DB (Postgres, tuned per
`deploy/tuning/postgresql.conf`), size JVM heap modestly, enable
caching, front with Caddy. Keep realms in IaC.
**Verdict:** keep; do not hand-roll auth.

---

## Explicit verdicts (do-not-adopt / not-present / external)

### Fluvio — DO NOT ADOPT
**Evidence:** redundant with the existing Kafka backbone (AR-01 already
satisfied end-to-end: producers, consumers, CDC, retention).
**Re-validated Wave 31 (docs/FLUVIO.md):** verdict confirmed — no
production-grade Go client (first-party clients are Rust/Python/Node),
deliberately Kafka-wire-incompatible, vendor-published benchmarks only,
and SmartModules duplicate work our Go consumers already do. The one
honest niche (edge/agent offline buffering on ARM devices) is out of
scope for the current architecture and is NOT adopted; re-check
triggers are listed in docs/FLUVIO.md.
**Verdict:** not present, do not adopt. A second streaming system would
split ordering semantics, operational knowledge, and audit retention
policy for zero capability gain.

### APISIX — not present
**Evidence:** the edge is Caddy (docs/CADDY.md).
**Verdict:** not present. Caddy is the adopted edge; APISIX is optional
later, deployed *behind* Caddy if its plugin ecosystem becomes
necessary — never as a second public edge.

### open-appsec — not present
**Evidence:** no WAF/ML-HTTP-security component in deploy/.
**Verdict:** not present. Path: the community Caddy module if WAF
coverage is wanted at the edge, or an NGINX sidecar with ModSecurity
in front of sensitive services. Not blocking at current threat model.

### Permify — 7/10 (adopted as staff policy plane)
**Evidence:** adopted for STAFF authorization — zero-dep REST client +
Authorizer seam (`internal/permify/`), choke-point middleware in
member-svc, shadow→enforce migration (docs/PERMIFY.md); member
self-service stays claim-based (`OwnsRSA`).
**Tuning:** client timeout 500ms + 30s decision cache with write-
through invalidation (`PERMIFY_TIMEOUT`/`PERMIFY_CACHE_TTL`); Permify
itself runs stateless on the platform Postgres (`deploy/permify/`,
`deploy/k8s/permify.yaml`).
**Verdict:** adopted. Runs shadow-first (decisions logged, never
enforced) with fail-closed approval/settle/move-money classes and
fail-open reads; in-code dual control remains primary for
maker-checker. In-process RBAC remains the fallback plane.

### Mojaloop — score 6/10
**Evidence:** Wave 18 ships the DFSP connector (`internal/mojaloop`,
docs/MOJALOOP.md): FSPIOP parties/quotes/transfers, idempotent
receive/payout state machine, JWS (fail-closed) and fulfil/condition
seams, a local hub simulator (`cmd/mojaloop-sim`), and durable
`mojaloop_transfer` anchors (0037, terminal-state WORM). All settlement
postings route through the Wave 16 ledgerswitch backend, so hub
settlement is **TigerBeetle-primary in `LEDGER_BACKEND=dual`** — the
strategic fit below. Hub onboarding (URL, DFSP id, JWS keys, mTLS
certs) remains external and fails closed when absent.
**Verdict:** adopted as the interoperability rail alongside NIBSS /
Nigerian instant rails (docs/PENCOM-RAILS.md, docs/RAILS.md) — 6/10:
connector + TB settlement integrated, production onboarding external.
Answering the recurring database question factually: Mojaloop's
central ledger has run on **MySQL** since the project's early days,
and the Mojaloop Foundation is officially migrating it to
**TigerBeetle** — implementation phase 2026, preview release coming.
**Postgres is NOT the migration target.**
If an operator is stuck on MySQL in the meantime, the short InnoDB
tuning list:
- `innodb_buffer_pool_size` = 70–80% of RAM (the single biggest lever);
- `innodb_flush_log_at_trx_commit = 1` for ledger-grade durability
  (2 or 0 trades ~1s / more of acknowledged writes for throughput —
  same never-tune discipline as `synchronous_commit` here);
- `innodb_flush_method = O_DIRECT` (no double buffering);
- `innodb_log_file_size` / redo log sized for ≥1h of peak writes;
- `innodb_io_capacity` matched to the disks (2,000+ on NVMe);
- `sync_binlog = 1` if binlog/CDC is enabled.

### DAPR — adopted as optional sidecar (Wave 24)
**Evidence:** `internal/dapr` (zero-dep sidecar client: Invoke with
direct-HTTP fallback, structured-CloudEvent Publish, env-gated Noop);
`internal/workflow` notification dispatch routes through service
invocation with fallback; `events.Fanout` adds the Dapr sink beside the
Kafka bridge in member-svc/benefit; cmd/notification serves
`GET /dapr/subscribe` + topic handlers. Deploy: deploy/dapr/
(components + resiliency `pfadefault`), compose sidecars for
member-svc/notification/worker, k8s `dapr.io/*` annotations.
**Verdict:** adopted (user directive, Wave 24 — supersedes the earlier
"optional/rejected" note). Strictly optional and fail-soft:
`DAPR_HTTP_PORT` unset → Noop client and the direct bindings remain
primary; a down sidecar degrades to direct with a loud log and never
blocks money paths. What it buys: platform mTLS between services
(k8s), declarative resiliency policies, and broker abstraction
(Redis dev ↔ Kafka prod anchor behind `pfaengine-pubsub`). Live-
verified end-to-end with real daprd v1.19.3 — see docs/DAPR.md.

---

## Million-TPS roadmap

Honest starting point: **the Postgres journal is the near-term
bottleneck.** It is a single-writer system; the tuning in
`deploy/tuning/postgresql.conf` stretches it (WAL, autovacuum, pooling,
partitioning) but cannot change the architecture. The scale-out answer
is TigerBeetle behind the AC-05 gate — TigerBeetle's published
**>900,000 transfers/sec** (newsletter, Sep 2026) is the ceiling anchor,
versus roughly **~7,000 transfers/sec** for relational stored-procedure
ledgers. Everything below keeps the money path correct while the gate
matures.

**Language roles:**
- **Go — services / fan-out.** All API and domain services
  (`cmd/*`, `internal/*`) fan out requests, publish events, and
  orchestrate. Go's per-connection model + the Wave-17 Kafka producer
  batching (100 msgs / 10ms / lz4 / acks=all) is the throughput
  multiplier at the edges.
- **Rust — ledger-core hot path.** `ledger-core/` owns the hot
  debit/credit math; keep it allocation-light and batch-shaped so it
  maps 1:1 onto TigerBeetle's batch API (≤8,189 transfers/request) when
  AC-05 flips.
- **Python — ML scoring, async, off the money path.** `ml/` scores
  asynchronously via the event backbone; it must never sit inside a
  ledger transaction. Python's throughput limits are irrelevant because
  it is never in the synchronous path.

**Load leveling:** queue-based load leveling everywhere the money path
isn't — Kafka consumer groups (`<svc>-<topic>`, at-least-once with
idempotent handlers) absorb payroll-run and remittance bursts; Temporal
dispatch caps (`temporal-dynamicconfig.yaml`) shed overload as
retryable errors instead of wedged clusters.

**The sequence:**
1. Stretch the PG journal (done — this wave's tuning).
2. Partition `ledger_entry` monthly; detach-and-archive to the
   lakehouse (recommendation in postgresql.conf).
3. Prove all six AC-05 capabilities with evidence (`internal/tbgate`),
   including 72h soak and replay parity.
4. Cut the hot ledger path to TigerBeetle with client batching +
   pipelining; PG remains the audit/replay journal via CDC.
5. Scale Go services horizontally behind Caddy; Kafka partitions scale
   fan-out; the journal is no longer the single writer.

That is the credible million-TPS path: not one magic component, but
batching at every hop and a ledger engine built for exactly this.

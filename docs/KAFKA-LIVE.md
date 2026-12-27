# KAFKA-LIVE — Kafka event backbone, live verification

Wave-verify track: the event backbone (`internal/stream`, AR-01) had never
run against a real broker. This documents the first live run: a single-node
KRaft broker wired into the api-gateway webhook consumer path, the producer
tuning verified on disk and on the wire, consumer-group restart behaviour,
and three live-found bugs (all fixed in the same commit).

## 1. Versions / topology

- Apache Kafka **3.8.1** (Scala 2.13 binary tarball from
  `archive.apache.org/dist/kafka/3.8.1/kafka_2.13-3.8.1.tgz`), KRaft mode
  (`process.roles=broker,controller`, no Zookeeper), OpenJDK 17.0.20.
- Single combined broker+controller on `127.0.0.1:9092` (controller on
  9093). Cluster ID `Qe8X_LDzR1eqmV9OG6NUsQ`.
- Client: `github.com/segmentio/kafka-go v0.4.47` via `internal/stream`.
- api-gateway built from this tree, run with
  `KAFKA_BROKERS=127.0.0.1:9092 AUTH_DEV_MODE=true`.

```sh
CID=$(kafka-storage.sh random-uuid)
kafka-storage.sh format -t $CID -c server.properties   # KRaft storage
kafka-server-start.sh server.properties                # broker up in ~4s
```

## 2. Broker config: tuned file vs applied

`deploy/tuning/kafka.properties` keys applied verbatim to the KRaft
`server.properties` (all single-broker compatible):

| Key | Value applied |
|---|---|
| `num.io.threads` / `num.network.threads` | 8 / 4 |
| `socket.send.buffer.bytes` / `socket.receive.buffer.bytes` | 1048576 both |
| `socket.request.max.bytes` | 104857600 |
| `queued.max.requests` | 500 |
| `log.retention.hours` | 2160 (90 d — set, not validated, §7) |
| `log.retention.check.interval.ms` | 300000 |
| `log.segment.bytes` | 1073741824 |
| `log.roll.hours` | 168 |
| `message.max.bytes` | 10485760 |
| `unclean.leader.election.enable` | false |
| `compression.type` | producer |

**Deliberately NOT applied** (prod-only in the tuned file, meaningless or
harmful on one broker): `default.replication.factor=3`,
`min.insync.replicas=2`. `num.partitions` is left at the Kafka default (1)
— the tuned file does not pin it. Single-node musts added:
`offsets.topic.replication.factor=1`,
`transaction.state.log.replication.factor=1`,
`transaction.state.log.min.isr=1`.

Live proof the broker defaults took effect: auto-created topics inherit
them — `kafka-topics.sh --describe contribution.posted` showed
`Configs: compression.type=producer,segment.bytes=1073741824,
max.message.bytes=10485760,unclean.leader.election.enable=false`.

## 3. End-to-end produce → consume (webhook path)

The api-gateway consumes the four dispatched topics
(`contribution.posted`, `kyc.verified`, `claim.decided`,
`transfer.state.changed`) with group `api-gateway-<topic>`
(`cmd/api-gateway/main.go`) and fans envelopes out to tenant webhooks via
`internal/webhk` (HMAC-signed HTTP sender).

Live transcript:

1. `POST /v1/webhooks {url: http://127.0.0.1:19000/hook, secret: …,
   events: ["contribution.posted"]}` → `{"id":"wh-1",…}` (receiver: a
   stub HTTP server logging body + signature).
2. Produced envelopes through the **production `stream.Publisher`** (same
   code path as member-svc's `BusAdapter`, driven by a small Go driver
   importing `internal/stream`).
3. The gateway's Kafka consumer picked them up and dispatched:
   `GET /v1/webhooks/deliveries` →
   `{"id":"whd-6","event":"contribution.posted","delivered":true,
   "attempts":1,"status_code":200,
   "signature":"sha256=96fc971e657ee469…"}` — and the receiver logged the
   matching `X-Pfa-Signature: sha256=96fc971e…` header. End-to-end HMAC
   chain verified over a real broker.

The repo's own gated test also ran live:
`TEST_KAFKA_BROKERS=127.0.0.1:9092 go test ./internal/stream/ -run
TestKafkaKeyedOrderingIntegration` → **PASS (18.8s)** — 100 keyed
envelopes through the production Publisher, per-key ordering + payload
integrity asserted on read-back.

## 4. Producer tuning live (batch 100 / 10 ms, lz4, acks=-1)

### 4.1 Batching — on-disk proof

500 envelopes produced at 32-way concurrency with the defaults
(`KAFKA_PRODUCER_BATCH_SIZE=100`, `KAFKA_PRODUCER_BATCH_TIMEOUT_MS=10`),
then the segment dumped with `kafka-dump-log.sh --print-data-log`:

- **17 RecordBatches for 500 messages** — sizes 6, 16, 31, then 14 × 32
  (fill limited by the 32 in-flight callers, not by BatchSize=100).
- Batch `CreateTime` cadence ≈ **11 ms** — the 10 ms `BatchTimeout`
  (linger) is the flush trigger under bursty concurrency.
- Every batch header: `compresscodec: lz4`. 500 JSON envelopes ≈ 120 kB
  raw landed as ~13.6 kB on disk.

(Note: kafka-go coalesces *concurrent* `WriteMessages` calls into the open
per-partition batch under the writer mutex — the `BusAdapter` one-call-per-
event pattern still batches when request handlers overlap.)

### 4.2 acks — on-the-wire proof

A loopback tee proxy (127.0.0.1:19093→9092) captured the client→server
bytes; ProduceRequests (non-flexible, v≤8) parsed at the
`transactional_id`/`acks`/`timeout_ms` offsets:

| Run | Wire bytes | Meaning |
|---|---|---|
| default (`KAFKA_PRODUCER_REQUIRED_ACKS` unset) | `FF FF FF FF 00 00 13 87` | txn=null, **acks=-1 (all)**, timeout 4999 ms |
| `KAFKA_PRODUCER_REQUIRED_ACKS=1` | `FF FF 00 01 00 00 13 87` | txn=null, **acks=1**, timeout 4999 ms |

So the env knob reaches the wire exactly as documented in
`internal/stream/kafka.go`.

### 4.3 What acks=-1 cannot prove on one broker

For completeness: a topic created with `min.insync.replicas=2` on this
single broker (ISR size 1 < minIsr 2) still **accepted** acks=all produces
(Java console producer and kafka-go alike — offsets advanced, no
`NotEnoughReplicas`). The min-ISR produce guard is only meaningful at
RF ≥ 2; do not treat this single-broker run as evidence of the
durability story. That needs the 3-broker RF=3/minIsr=2 topology the
tuned file targets.

## 5. Consumer-group restart (rejoin, no loss)

1. Gateway stopped with SIGTERM at committed offset **8**
   (`kafka-consumer-groups.sh --describe
   api-gateway-contribution.posted`).
2. 5 envelopes produced while down → `LOG-END-OFFSET=13, LAG=5`.
3. Gateway restarted: the consumer rejoined the same group, resumed at
   offset 8, and dispatched **all 5 backlogged envelopes** plus 2 more
   produced live — deliveries `whd-2..whd-8`, lag back to **0**.

Offset-commit behaviour (verified, matches code comments): the reader
commits asynchronously with `CommitInterval=1s`. The receiver log shows
the expected at-least-once fallout — after the broker restarts during the
session, the first three envelopes (`…-000000/1/2`) were redelivered 2–3×
each (commits not flushed before the interruption). Handlers MUST stay
idempotent on the envelope ID (already the contract: `internal/stream`
doc comment, `webhk` deliveries dedupe). No message was ever lost; only
redelivered.

## 6. Bugs found live (all fixed in this commit)

1. **Publisher could never create topics** — kafka-go defaults
   `AllowAutoTopicCreation=false`, so on brokers with
   `auto.create.topics.enable=true` (the dev-compose default; no
   topic-provisioning step exists anywhere in deploy/) the first publish
   to every topic failed `[3] Unknown Topic Or Partition` and the
   `BusAdapter` silently dropped events. Fixed by setting
   `AllowAutoTopicCreation: true` on the Writer. Hardened prod brokers
   that pre-create topics are unaffected by the flag.
2. **First publish raced asynchronous topic creation** — even with (1),
   the very first produce to a fresh topic came back `[3]` while the
   broker created the topic a moment later. `Publisher.Publish` now
   retries once after 500 ms (bounded by ctx; BusAdapter caps at 5 s).
   Before the fix the gated integration test failed 100% of runs; after,
   it passes (§3).
3. **Consumer group starved when joining before topic creation** — the
   api-gateway group member joined while the topic did not exist and was
   assigned **zero partitions** (`--members --verbose`: `#PARTITIONS 0`),
   consuming nothing forever with no error logged. Fixed with
   `WatchPartitionChanges: true` (5 s poll, triggers rebalance on the
   0→1 partition transition). A/B: pre-fix member sat at 0 partitions for
   minutes; post-fix a consumer started on an absent topic consumed 3/3
   produced messages within seconds.
4. Doc bugs: `deploy/tuning/kafka.properties` claimed a nonexistent
   `KAFKA_COMPRESSION` env (lz4 is hardcoded); `internal/events` doc
   comment referenced a nonexistent `deploy/kafka-topics.yaml`. Both
   corrected.

## 7. Honest gaps

- **Single broker**: no RF=3, no `min.insync.replicas=2`, no ISR-shrink /
  broker-kill failover testing; acks=-1 durability unproven (§4.3).
- **Retention unvalidated**: `log.retention.hours=2160` is set but a
  90-day retention horizon was (obviously) not observed.
- **No topic provisioning step exists in deploy/** — the platform relies
  on broker auto-creation (now working, bug #1), so topics get broker
  defaults, not deliberate per-topic configs (partitions=1 everywhere).
- Single partition topics: the Hash-balancer per-aggregate ordering proof
  (integration test) exercises one partition only; multi-partition
  ordering is asserted but not exercised against distinct partitions.
- The webhook dispatcher registry is in-memory: gateway restart loses
  registrations (observed live — re-registration required after restart).

---

## 8. Wave 31 appendix — throughput probe + compression tunable

**Status: LIVE.** Same topology as §1 (single-node KRaft 3.8.1, OpenJDK
17, `127.0.0.1:9092`, broker config per §2; the sandbox is 2 vCPU and
the JVM shares it with the test binary — treat absolute numbers as a
floor, not a ceiling). Tarball re-fetched from archive.apache.org and
persisted to `/mnt/agents/toolchains/kafka_2.13-3.8.1.tgz`.

**Harness:** `internal/stream/kafka_live_bench_test.go`
(`TestKafkaLiveThroughput`, gated on `TEST_KAFKA_BROKERS`, skipped by
default — unit runs stay hermetic). Payload: a ~1KB JSON
`events.Envelope` (1,024 bytes on the wire) in a
mojaloop-transfer-committed shape; produced through the PRODUCTION
`Publisher` with the default profile (batch 100, linger 10ms, lz4,
acks=-1). Measured 2026-12-27, three consistent runs:

| Measurement | Value | Notes |
|---|---|---|
| Produce, 1 caller (synchronous BusAdapter path) | **~88 msg/s** | 500 msgs in 5.68 s. Each `Publish` is its own batch + 10 ms linger — this is the per-call cost of the sync design, not a regression. |
| Produce, 32 concurrent callers | **~3,010 msg/s (≈3.1 MB/s payload)** | 20,000 msgs in 6.6 s. How real services fill batches: many engine goroutines share the per-topic writer. |
| Consume, fresh group, drain | **~6,500 msg/s** | 20,500 msgs in 3.15 s (`CommitMessages` every 1000). |
| Steady-state e2e latency (16 concurrent producers, 2,993 samples) | **p50 ≈ 2.05 s, p99 ≈ 3.0 s** | ARTIFACT-DOMINATED, recorded honestly: the fresh consumer group's JOIN takes ~1–3 s on this tiny broker while all 3k messages accumulate; latency ≈ time-behind-the-join, not per-message path cost. Per-message path is linger-scale (10 ms) on a warm group — consistent with the integration test observing delivery within seconds end-to-end including group setup. |

**Keyed ordering + payload integrity re-verified live:**
`TestKafkaKeyedOrderingIntegration` PASS (18.8 s, incl. group join).

**Tunables:** batch size / linger / acks were already env-driven
(W17/W26). Wave 31 adds `KAFKA_PRODUCER_COMPRESSION`
(lz4|snappy|gzip|zstd|none, default **lz4**, fail-closed to lz4 with a
logged warning — `compressionFromEnv`), closing the "lz4 is hardcoded"
gap noted in §6 item 4. Codec choice matters mostly on broker/consumer
CPU and network; lz4 remains the right default for JSON envelopes.

**Reading the numbers honestly:** ~3k msg/s at 32 callers is
sandbox-bound (2 vCPU shared JVM+test, single partition, default
broker auto-created topics). Published single-node Kafka numbers on
dedicated hardware are 50k–500k msg/s depending on payload/acks; the
platform's measured event rate (webhooks + engine fan-out) is orders
of magnitude below even our sandbox floor, so the backbone is not the
bottleneck. The actionable finding is the **synchronous single-caller
cost (~88 msg/s)**: any future hot engine path that publishes from ONE
goroutine must either batch events itself or accept ~10 ms per event.

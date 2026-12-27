# FLUVIO — re-validation verdict (Wave 31, Track B)

**Verdict: CONFIRMED DO-NOT-ADOPT for the platform core.** The original
decision (docs/INFRA-TUNING.md §Fluvio) stands, for stronger reasons in
2026 than when it was first written. One **optional, out-of-scope
niche** is acknowledged honestly at the bottom — it changes nothing
about the deployed backbone.

## Why the decision stands

1. **No production-grade Go client.** PFAEngine is a Go monorepo.
   Fluvio's first-party clients are Rust, Python and Node.js
   (fluvio.io docs, 2025); the only Go binding is the community
   `avinassh/fluvio-go` FFI shim — unmaintained, unversioned against
   current Fluvio, and CGO-bound. Our Kafka client
   (`segmentio/kafka-go v0.4.47`) is pure Go, live-verified against a
   real broker every wave (docs/KAFKA-LIVE.md), and had three real
   production bugs found and fixed against it (W26). Replacing that
   with an FFI shim maintained by one person is a regression in
   operability, not an upgrade.

2. **Deliberately Kafka-wire-incompatible.** Fluvio explicitly chose
   NOT to speak the Kafka protocol (confirmed in independent coverage,
   Oct 2025). Every Kafka-speaking component we run — Debezium CDC into
   the lakehouse (docs/CDC.md), the Dapr `pubsub.kafka` component
   (deploy/dapr/components/pubsub-kafka.yaml), `internal/stream`,
   kafka-topics.yaml tooling — would need replacement simultaneously.
   Redpanda/AutoMQ/WarpStream went the opposite way (Kafka-compatible)
   for exactly this reason: protocol compatibility IS the moat.

3. **Kafka is live-verified here, Fluvio never has been.** Our Kafka
   path has measured single-node numbers (this wave: ~3,000 msg/s
   produce at 32 concurrent callers, ~6,500 msg/s consume, 1KB
   envelopes — docs/KAFKA-LIVE.md appendix), tested ordering/replay
   semantics, tuned retention, and a documented failure-mode list.
   Fluvio's headline numbers (391 MB/s, ~50 MB idle RAM, p99 < 15 ms)
   come from **vendor-published benchmarks** (InfinyOn, Feb 2025) on
   baremetal/cloud VMs — unverified by us, and the vendor's own
   ecosystem remains thin: fewer connectors, no Schema-Registry
   equivalent, no books, limited third-party ops tooling
   (independent assessment, Oct 2025: "limited production validation").

4. **SmartModules don't map onto our problem.** WASM inline
   transforms are Fluvio's differentiator, but our stream consumers
   (notification fan-out, fraud features, audit mirrors) already run
   as Go services with full access to the platform's stores and typed
   event envelopes; the transformation work they do is deliberately
   in-process and test-covered. Moving it into WASM modules deployed
   broker-side would split the code across two toolchains for zero
   measured latency need.

5. **Footprint is not a constraint.** Fluvio's real advantage is a
   ~37 MB single binary and ~50 MB idle RAM vs a JVM broker at ~1 GB.
   We run one broker per environment on nodes where Postgres,
   TigerBeetle and the Go services dominate memory; broker RAM has
   never appeared in any capacity review (docs/INFRA-TUNING.md).

## The honest niche (NOT adopted)

Where Fluvio is genuinely interesting — and where Kafka legitimately
cannot go — is **edge/agent offline buffering**: ARM-class devices
with intermittent connectivity that buffer days of events locally and
mirror to the cloud on reconnect (this is InfinyOn's stated focus, and
the one place its 37 MB/50 MB footprint is decisive; Kafka cannot run
there at all). IF the platform ever ships on-premise branch collectors
or offline-first field agents with a local event buffer, Fluvio (or
NATS JetStream leaf nodes) is the right shape for that tier. That is a
**future, separately-scoped decision** with its own threat model and
verification plan — it is explicitly **out of scope for the current
architecture and is not adopted**. The platform backbone stays Kafka.

## Re-check triggers

Re-open this verdict only if: (a) Fluvio ships a supported pure-Go or
Kafka-compatible client; (b) an edge/offline tier enters the product
roadmap; or (c) Kafka ops cost becomes a measured line item in an
infra review. Until then the §Fluvio entry in INFRA-TUNING.md stands,
updated to point here.

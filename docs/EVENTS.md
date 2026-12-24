# Event Backbone — consumption patterns

The Wave-3 event backbone (`internal/events`, AR-01) publishes domain
envelopes either in-process (`events.Bus`, dev/tests) or to Kafka
(`internal/stream.Publisher`, when `KAFKA_BROKERS` is set). This note
covers the consumer side and the member-svc onboarding bridge (Wave 5).

## Producer side

Every engine takes an `events.Publisher` via `SetBus`. With
`KAFKA_BROKERS` unset the services share one in-process `*events.Bus`;
with it set they wrap `stream.NewPublisher(brokers).BusAdapter()`, which
is **publish-only** — publish failures are logged and swallowed so a
broker outage never breaks an engine state transition.

## Consumer side (`internal/stream`)

`stream.Subscribe(ctx, brokersCSV, topic, group, handle)` runs the
resilient Kafka consumer used by the api-gateway webhook fan-out:

- lazy connect: a broker that is down at boot only warns; read/connect
  failures retry with exponential backoff (100ms → cap 5s) until `ctx`
  is cancelled;
- consumer group `<service>-<topic>` (`groupID`): each service gets an
  independent copy of the stream;
- at-least-once delivery (offset commits on a 1s interval);
- graceful shutdown: cancelling `ctx` stops the reader goroutine and
  closes the reader.

Services that consume depend on the `stream.Consumer` interface
(`Subscribe(ctx, topic, group, handle)`); `stream.NewConsumer(brokers)`
returns the production `KafkaConsumer`, and unit tests substitute a fake
— no broker required (mirror of the publisher's `BusAdapter` seam).

## member-svc onboarding bridge (kyc.verified)

`subscribeEvents` (cmd/member-svc/onboarding.go) advances person-facing
onboarding cases when a `kyc.verified` decision lands: the verified
subject is matched against open cases by case ID (self-service eKYC
session against the case) or by RefID (KYC refresh on a linked member),
the identity-evidence steps (nin_verify, bvn_validate, liveness_enroll)
are backfilled, and the activation hook runs when identity evidence was
the last gap. NDPA consent and RSA opening stay manual; maker-checker
pipelines (EMPLOYER/STAFF/TENANT) are untouched.

The bridge topics live in one list, `onboardingBridgeTopics`
(currently just `kyc.verified`), and both subscription paths resolve the
handler through the same `onboardingBridgeHandler` mapping — the
in-process bus subscription and the Kafka consumer run literally the
same handler, so the two paths cannot drift.

| Deployment | Publish | Bridge delivery |
|---|---|---|
| `KAFKA_BROKERS` unset | in-process `events.Bus` | in-process subscription (`subscribeEvents`) |
| `KAFKA_BROKERS` set | Kafka `BusAdapter` (publish-only) | resilient Kafka consumer, group `member-svc` (`subscribeKafkaEvents`) |

Delivery semantics are at-least-once; redelivery is safe because
`onboarding.AdvanceKYCVerified` is idempotent (no-op once the
identity-evidence steps are backfilled, `ErrCaseClosed` on terminal
cases) and `maybeActivate` links the entity ref exactly once. Note: a
duplicate delivery appends a duplicate `onboarding.kyc.verified` audit
record (the advance itself is a no-op) — cosmetic only.

The consumer context is a `signal.NotifyContext` created next to the bus
wiring in main: SIGINT/SIGTERM cancels it, so consumers stop inside the
same graceful-shutdown window the HTTP server drains in.

Broker-free tests: `cmd/member-svc/kycbridge_kafka_test.go` proves the
shared handler over a fake `stream.Consumer` (wiring, advance, dual-path
idempotency); `internal/stream/kafka_consumer_test.go` proves the
consumer loop stops on context cancel with an unreachable broker.

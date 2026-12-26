# DAPR.md — Dapr service invocation + pub/sub (Wave 24)

**Status:** adopted as an OPTIONAL sidecar (user directive, Wave 24 —
supersedes the earlier "not present; optional sidecar" note in
docs/INFRA-TUNING.md). Zero new go.mod dependencies (stdlib `net/http`
only). Direct wiring remains the primary path and the fallback.

## ADR

**Context.** The platform's services already talk directly:
`internal/workflow` activities POST to notification-svc; engines publish
canonical envelopes through `internal/events` (in-process bus) or
`internal/stream` (Kafka bridge). docs/INFRA-TUNING.md previously
recorded Dapr as "not present; optional sidecar … would add a hop on the
money path".

**Decision (user directive).** Implement Dapr service invocation and
pub/sub for real, under the same invariant that governs the
permify/keycloak seams: **Dapr is an optional sidecar**.

- `DAPR_HTTP_PORT` unset → `internal/dapr` returns a Noop client; every
  caller keeps the pre-existing direct path (identical behaviour to
  before Wave 24).
- Sidecar configured but down/unreachable → **degrade to the direct path
  with a loud log, never block a money path**. `Invoke` transport errors
  are returned to the caller, which falls back to direct HTTP
  (`internal/workflow` `Activities.notify`); `Publish` errors are
  logged-and-swallowed by the `BusAdapter` exactly like the Kafka
  `stream.BusAdapter` — an event-sink outage never breaks an engine's
  state transition.
- A non-2xx answer **through** the sidecar is the target app's
  authoritative answer (`*dapr.HTTPError`): no fallback duplicate —
  important for at-least-once-safe notification dispatch.
- Bounded time everywhere: 2s default client timeout
  (`DAPR_TIMEOUT_MS`), one bounded retry (50ms backoff) on
  connection-refused only (sidecar mid-boot).

**What Dapr buys us** (and what it does not):

| Capability | Before Wave 24 | With the sidecar |
| --- | --- | --- |
| Service-to-service mTLS | hand-rolled bearer tokens (`internal/svctoken`) | platform mTLS between sidecars (k8s Sentry; dev compose keeps it off — see deploy/dapr/config.yaml) |
| Resiliency policies | per-call-site timeouts only | declarative retry/circuit-breaker (`pfadefault`, deploy/dapr/resiliency.yaml) applied uniformly |
| Broker abstraction | Kafka bridge hard-wired via `KAFKA_BROKERS` | `pfaengine-pubsub` component: Redis Streams (dev) ↔ Kafka (prod anchor) with no code change |
| Service discovery | static `*_SERVICE_URL` env vars | app-id addressing (`DAPR_NOTIFICATION_APP_ID`) |

**Not adopted:** actors, workflows-as-code, bindings, state stores,
secrets stores — the platform's Postgres/snapshot persistence and Vault/
ESO secrets are deliberate and stay. Dapr never sits on a money path
authoritatively: the in-memory engine state + Postgres journal remain
the source of truth; the event log replays on recovery.

## Topology

```
┌────────────┐  loopback   ┌──────────────┐   mTLS/app-id    ┌──────────────┐  loopback  ┌────────────┐
│ worker     │────────────▶│ worker-daprd │─────────────────▶│notification- │───────────▶│notification│
│ activities │  :3500      │ (app-id:     │  service         │daprd         │  :3500     │ :8089      │
│ notify()   │             │  worker)     │  invocation      │ (app-id:     │            │ send API   │
└────────────┘             └──────────────┘                  │  notification│            └────────────┘
                                                             └──────┬───────┘
┌────────────┐             ┌──────────────┐                       │ POST /dapr/events/<topic>
│ member-svc │──Fanout────▶│member-svc-   │   pub/sub             ▼
│ engines    │  (events.   │daprd         │────────── redis stream `claim.decided` etc.
│ SetBus     │   Fanout)   │ (publishes   │           (consumer group "notification")
└────────────┘             │  CloudEvents)│
                           └──────────────┘
```

**Service invocation (real call site):** `internal/workflow`
`Activities.notify` — the durable-workflow notification dispatch
(transfer SLA alarms, claim escalations, liveness reminders, NOK
notices) — routes through the caller's sidecar
(`POST /v1.0/invoke/{DAPR_NOTIFICATION_APP_ID}/method/v1/notifications/send`)
with the same tenant/auth headers, falling back to the direct
`NOTIFICATION_SERVICE_URL` call on any transport error. This is the
member-svc→notification dispatch surface (the activities run in the
Temporal worker; the compose stack gives the worker its own sidecar for
exactly this hop).

**Pub/sub:** `dapr.NewBusAdapter` is added as an additional event sink
via `events.Fanout` beside the active backbone (Kafka `stream.Publisher`
or the in-process bus) in `cmd/member-svc` and `cmd/benefit`. Envelopes
(claim decided, liveness due, …) are published to pubsub component
`pfaengine-pubsub` under their canonical `events.Topic*` names.
`cmd/notification` serves `GET /dapr/subscribe` (programmatic
subscription discovery) plus one POST handler per notification-relevant
topic; deliveries reuse the **same templated-send pipeline** as
`POST /v1/notifications/send` (`notify.Service.Send` +
`normalizeAlarmVars`), keyed off the event topic. Poison events are
acknowledged (`200 {"status":"skipped"}`) so a bad payload never
hot-loops the subscription; only malformed CloudEvents get 4xx.

**Wire format (documented choice):** structured **CloudEvents 1.0**
(`Content-Type: application/cloudevents+json`). The canonical
`events.Envelope` rides unchanged under `.data`, so Dapr-delivered
events decode byte-identically to the Kafka and in-process buses — no
forked schemas. Raw-payload publishing (`metadata.rawPayload=true`)
was rejected: it would drop the CloudEvent routing metadata and diverge
the Dapr payload shape from the other buses' envelopes.

## Component matrix

| Component | Dev | Prod anchor | Consumers |
| --- | --- | --- | --- |
| `pfaengine-pubsub` | `pubsub.redis` (deploy/dapr/components/pubsub-redis.yaml, `redis:6379`) | `pubsub.kafka` (deploy/dapr/components/pubsub-kafka.yaml — anchor; brokers from cluster secrets) | member-svc, benefit (publish); notification (subscribe); worker (invoke) |
| Resiliency `pfadefault` | deploy/dapr/resiliency.yaml | same | all apps + pubsub component |
| Runtime config `pfaengine-config` | deploy/dapr/config.yaml (mTLS off for local loopback sidecars, metrics :9090, tracing off) | k8s: mTLS via Sentry stays ON | all sidecars |

**Env contract** (per app): `DAPR_HTTP_PORT` (unset ⇒ Noop),
`DAPR_APP_ID`, `DAPR_TIMEOUT_MS` (default 2000),
`DAPR_NOTIFICATION_APP_ID` (default `notification`, worker/member-svc).

**Deployment wiring:**

- `deploy/docker-compose.yml`: `placement` (daprio/placement), `redis`
  (dev broker), and one daprd per app using the documented self-hosted
  compose pattern — `network_mode: service:<app>` so the sidecar is
  loopback-reachable from the app exactly like a k8s pod
  (member-svc-daprd, notification-daprd, worker-daprd). All three are
  optional: stop them and unset `DAPR_HTTP_PORT` → direct paths only.
- `deploy/k8s/services.yaml`: `dapr.io/enabled: "true"` +
  `dapr.io/app-id` + `dapr.io/app-port` + `dapr.io/config` annotations on
  the member-svc and notification Deployments. Add the same annotations
  to the worker Deployment to enable the sidecar invocation hop there.

## Verification

**Live-verified 2026-12-26** against the real `daprd` v1.19.3 binary
(downloaded from github.com/dapr/dapr/releases, single static binary)
and the real built `notification` service — no mocks:

1. **Service invocation, sidecar→sidecar→app.** Two sidecars
   (`member-svc` :3510, `notification` :3500→app :8089), then both a raw
   call and the real `internal/dapr` client:

   ```
   $ curl -X POST http://127.0.0.1:3510/v1.0/invoke/notification/method/v1/notifications/send \
       -H 'X-Tenant-ID: demo' -d '{"template_id":"member-notification","to":"+2348012345678","vars":{"ref":"clm-42"}}'
   {"id":"ntf-1","tenant_id":"demo","template_id":"member-notification","channel":"SMS",
    "to":"+2348012345678","body":"Dear customer, there is an update on your pension account
    regarding clm-42. ...","delivery_id":"dlv-1", ...}

   INVOKE OK (via internal/dapr Client, app-id member-svc → notification): {"id":"ntf-2", ...}

   PUBLISH (no component configured) err:
   dapr: sidecar responded 404: {"errorCode":"ERR_PUBSUB_NOT_FOUND", ...}

   INVOKE (dead sidecar :39999) err after 51ms: ... connect: connection refused
   ```

2. **Pub/sub end-to-end** (real broker: Redis 7.0.15 from the Debian
   pool, extracted with `dpkg-deb -x`; redis pubsub component mounted on
   both sidecars):

   ```
   $ curl http://127.0.0.1:8089/dapr/subscribe
   [{"pubsubname":"pfaengine-pubsub","topic":"claim.decided","route":"/dapr/events/claim.decided"},
    {"pubsubname":"pfaengine-pubsub","topic":"retiree.liveness.due","route":"/dapr/events/retiree.liveness.due"},
    {"pubsubname":"pfaengine-pubsub","topic":"contribution.posted","route":"/dapr/events/contribution.posted"}]

   $ redis-cli XINFO GROUPS claim.decided      # sidecar created consumer group
   name notification ...

   PUBLISH OK (internal/dapr Client → member-svc sidecar): claim.decided id=04a32f1d…

   $ curl http://127.0.0.1:8089/v1/notifications/audit -H 'X-Tenant-ID: demo'
   … ntf-3 member-notification to=RSA-77 "…regarding clm-77…"   # event-driven delivery
   $ redis-cli XLEN claim.decided
   1
   ```

   The `ntf-3` record is the full loop: `internal/dapr` Publish → redis
   stream → notification sidecar consumer → `POST /dapr/events/claim.decided`
   → the same templated-send pipeline as the direct API.

**Unit tests** (offline): `internal/dapr` (httptest fake sidecar —
invoke success, authoritative non-2xx, conn-refused retry+fail-soft,
structured CloudEvent publish, BusAdapter fail-soft, env fail-closed),
`internal/workflow` (sidecar success / fallback-to-direct on dead
sidecar / direct-only when unset / authoritative sidecar 4xx),
`cmd/notification` (`/dapr/subscribe` document, topic delivery sends
through the real pipeline, poison-event skip, malformed CloudEvent 400),
`internal/events` (Fanout).

**Honestly queued / not verified here:** docker-compose up of the full
sidecar stack and the k8s injector path (no Docker daemon / cluster in
this sandbox); the Kafka pubsub anchor component is deliberately inert
placeholder until cluster secrets exist; mTLS between sidecars verified
only as "disabled in dev per config" — enable in k8s and re-verify
before production.

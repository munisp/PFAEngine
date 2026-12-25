# APISIX.md — APISIX API-management plane

APISIX 3.x (standalone, file-driven) is the platform's API-management
layer. It sits **behind** the Caddy edge: Caddy keeps TLS, WAF, edge rate
limiting and SPA serving; APISIX owns API-plane concerns (consumers,
per-route limits, request-id, metrics, consistent error envelopes).

Files:

| File | Purpose |
|---|---|
| `deploy/apisix/config.yaml` | Node config: standalone data plane, restricted Admin API, prometheus export |
| `deploy/apisix/apisix.yaml` | Route table / upstreams / consumers / global rules (hot-reloaded) |
| `deploy/docker-compose.yml` (`apisix` service) | Internal service, **no published ports** |
| `deploy/k8s/apisix.yaml` | ConfigMap + Deployment (2 replicas) + ClusterIP Service + HPA |

## 1. Architecture

```
                          ┌─────────────────────────────────────────────────┐
 client ──TLS──▶ Caddy ───┤ edge: auto-TLS, WAF seam, edge rate-limit,      │
 (80/443 only              │ SPA file_server (/staff/*, /*),                │
  published port)          │ identity-header strip, XFF/X-Real-IP honesty   │
                          └───────────────┬─────────────────────────────────┘
                                          │ /api/* (ALL API traffic)
                                          ▼
                          ┌─────────────────────────────────────────────────┐
                          │ APISIX standalone data plane (apisix:9080)      │
                          │ API mgmt: key-auth consumers, per-route         │
                          │ limit-req, request-id, prometheus, real-ip,     │
                          │ response-rewrite error envelope                 │
                          └───────┬───────────────────────────┬─────────────┘
                  /api/* (rest)   │                           │ /api/v1/webhooks/instant-rails
                                  │                           │ /api/v1/ussd/callback
                                  │                           │ /api/v1/webhooks/payroll/* (key-auth seam)
                                  ▼                           ▼
                       api-gateway:8080               member-svc:8096
                  (authn, HMAC identity             (vendor HMAC verified
                   header rewrite, fronts            app-side, fail-closed —
                   the other services)               gateway bypass preserved)
```

### Why both Caddy and APISIX (overlap, bounded)

They are both L7 proxies; the overlap is acknowledged and deliberately
partitioned:

| Concern | Owner | Why |
|---|---|---|
| TLS termination / ACME | Caddy | Best-in-class auto-HTTPS; WAF module seam lives here. |
| WAF (open-appsec) | Caddy | Edge must inspect before anything else; see `docs/CADDY.md` §2.2. |
| Edge rate limit (per-IP, coarse) | Caddy | Shed abusive traffic before it costs API-plane CPU. |
| SPA/static serving | Caddy | Static assets get zero value from API management — proxying them through APISIX adds a hop and a failure domain. |
| Consumers / credentials | APISIX | key-auth consumers, per-partner policy, future monetization tiers. |
| Per-route rate limit (fine) | APISIX | Route-aware limits (vendor webhook vs. member API vs. partner). |
| Request correlation | APISIX | `request-id` mints `X-Request-Id` for every API call (PenCom audit trail). |
| API metrics | APISIX | Prometheus per-route/status/upstream. |
| AuthN of members/staff | api-gateway (unchanged) | In-house HMAC authn stays the application authority. |

Rule of thumb: **Caddy decides whether traffic is welcome; APISIX decides
how API traffic is governed; the gateway decides who the caller is.**

## 2. Route table (`deploy/apisix/apisix.yaml`)

| Route id | Match | Methods | Upstream | Notes |
|---|---|---|---|---|
| `webhook-instant-rails` | `/api/v1/webhooks/instant-rails` (exact) | POST | `member-svc:8096` | Vendor settlement webhooks; app-side HMAC. limit-req 0.5 r/s burst 5. |
| `ussd-callback` | `/api/v1/ussd/callback` (exact) | POST | `member-svc:8096` | Africa's Talking USSD; limit-req 5 r/s burst 10. |
| `partner-payroll-webhooks` | `/api/v1/webhooks/payroll/*` | POST | `member-svc:8096` | **key-auth seam** for payroll/PenCom partners (see §3). |
| `api-via-gateway` | `/api/*` | any | `api-gateway:8080` | Everything else; limit-req 1.5 r/s burst 3 — stricter than the Caddy edge zone (100/min/IP ≈ 1.67 r/s). |

Exact-URI routes win over the `/api/*` prefix by radixtree longest-match —
the gateway-bypass topology from `deploy/k8s/ingress.yaml` is preserved,
but webhooks now also get request-id, metrics and per-route limits.

Every route carries: `request-id` (`X-Request-Id` echoed in the response),
`real-ip` (trusts the `X-Forwarded-For` chain **only** from Caddy's
pod/LAN addresses — PenCom IP/device audit stays honest end-to-end),
`proxy-rewrite` (pins the upstream `Host` header to the service name), and
`response-rewrite` (uniform `{"error":"upstream_unavailable",...}` envelope
on upstream 5xx; APISIX-native 401/429 bodies keep the rejecting plugin's
JSON).

## 3. Consumer / credential model

`key-auth` is the server-to-server mechanism for partners that should
authenticate at the API plane (employer payroll providers, PenCom rails
callbacks). Member and staff authN is unchanged: the in-house HMAC authn at
the api-gateway remains primary (docs/CADDY.md §2.4).

Consumers in `apisix.yaml`:

| Consumer | Purpose | Key source |
|---|---|---|
| `pencom-rails` | PENCAP/RTS/PSSP callbacks (docs/PENCOM-RAILS.md) | `$ENV://PENCOM_RAILS_CONSUMER_KEY` |
| `payroll-partner` | Employer payroll webhooks (docs/PAYROLL-PSSP.md) | `$ENV://PAYROLL_PARTNER_CONSUMER_KEY` |

Keys are `$ENV://` secret references resolved from container env at config
load — **never committed**. Compose: set the vars in `.env`. k8s: keys live
in the `pfaengine-secrets` Secret via ESO (`external-secrets.yaml`); add
`APISIX_ADMIN_KEY` and the consumer keys to the ESO contract when live.
Behaviour when unset: APISIX uses the literal `$ENV://...` string as the
key (fail-closed — unguessable) and logs a resolve error. Vault/AWS/GCP
secret managers are also supported via the `secrets:` resource
(`$secret://vault/...`) if the platform later adopts one.

Call pattern: `POST /api/v1/webhooks/payroll/... -H 'apikey: <key>'`.

Admin surface: `enable_admin: true` on `:9180` with `allow_admin`
restricted to loopback/pod/LAN ranges plus a mandatory `X-API-KEY`
(`deployment.admin.admin_key`, env-injected). It is **never published**:
no host port in compose, ClusterIP-internal in k8s.

## 4. Observability

- `prometheus` plugin (global rule) exports on a dedicated listener
  `:9091/apisix/prometheus/metrics` (no admin key needed; internal network
  only). Scrape alongside the Caddy `/metrics` (`docs/CADDY.md` §4.4) into
  the existing Grafana stack (`deploy/grafana/`, docs/OBSERVABILITY.md).
- Watch: per-route `apisix_http_status`, upstream latency histograms,
  limit-req 429 spikes, `X-Request-Id` coverage (join with gateway/audit
  logs on `X-Request-Id` for PenCom traceability).
- Failure visibility: Caddy 502s on `/api/*` with APISIX down are the
  primary alert (see §6).

## 5. Ops

- **Config changes (standalone)**: edit `deploy/apisix/apisix.yaml` (or the
  k8s ConfigMap). APISIX re-reads the file every second and hot-applies
  changes **only if the file ends with `#END`** — CI should check this.
  k8s: projected-Volume sync lags ~1 min; roll the Deployment for immediate
  apply. No restart, no worker replacement (hot memory update).
- **Consumer key rotation**: update the env var / Secret, then trigger a
  reload (standalone requires a reload for env changes: restart the pod or
  `docker compose restart apisix`). Plan zero-downtime rotation by adding
  the new consumer key as a second consumer, switching clients, then
  removing the old.
- **etcd upgrade path**: standalone trades a control plane for simplicity —
  config is GitOps-friendly and identical on every replica, but Admin-API
  writes are not persistent and per-replica `limit-req` counters are local
  (effective global limits scale with replica count). When multi-node
  dynamic config, strict global limits, or the Dashboard are needed:
  switch `deployment.role` to `traditional`, `role_traditional.
  config_provider` to `etcd`, point `deployment.etcd.host` at an etcd
  cluster (3-node, TLS), and manage routes via the Admin API. The route
  table translates 1:1 (same schema).
- **Image**: `apache/apisix:3.11.0-debian` (pinned stable at time of
  writing; verify newer 3.x tags before upgrades). Debian image ships
  `curl` (healthcheck). A rootless alternative is the `*-redhat` image if
  `runAsNonRoot` becomes mandatory (see the securityContext deviation note
  in `deploy/k8s/apisix.yaml`).

## 6. Failure modes (explicit)

| Component | Posture | Behaviour |
|---|---|---|
| APISIX down | **fail-closed** | Caddy returns 502 on `/api/*`; SPAs (served at the edge) stay up. Alert on edge 5xx ratio. |
| Upstream (gateway/member-svc) down | fail-closed | APISIX returns 502/503, rewritten to the uniform error envelope; Caddy passes it through. |
| key-auth misconfig (unset env) | **fail-closed** | Literal `$ENV://...` becomes the key — unguessable, so partner calls get 401; error log flags the resolve failure. |
| limit-req | fail-closed per route | Excess → 429 + `rejected_msg` JSON. Per-replica counters in standalone (see §5). |
| Standalone config drift | GitOps-managed | File-driven config = Git is the source of truth; Admin-API writes are ephemeral by design. Drift risk is an out-of-band file edit — mitigate with CI checksumming and the ConfigMap/compose bind-mount being the only delivery path. |
| Bad `apisix.yaml` (missing `#END`, invalid schema) | fail-safe | APISIX keeps the last-good in-memory config and logs the parse error — it does not flush routes on a bad file. |

## 7. Assumptions & deviations

1. **All API traffic transits APISIX** (Caddy no longer proxies webhooks
   directly to member-svc) — chosen over literal edge parity so every API
   call gets API-plane observability; the gateway-bypass *topology* is
   preserved inside APISIX.
2. **`real-ip` before `limit-req`**: APISIX's plugin ordering runs real-ip
   ahead of limit-req, so per-route limits key on the true client IP from
   the trusted XFF chain, not the Caddy pod IP. Verify with a load test
   before tightening limits.
3. **Partner route is a seam**: `/api/v1/webhooks/payroll/*` has no backend
   handler yet (member-svc 404s unknown paths); it exists to pin the
   credential model and is documented as an example.
4. **Standalone over etcd**: simplest production-viable for this platform
   (no new stateful dependency — NFR-11 on-prem parity); upgrade path in §5.

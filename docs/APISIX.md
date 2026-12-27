# APISIX.md — APISIX API-management plane

APISIX 3.x (standalone, file-driven) is the platform's API-management
layer. It sits **behind** the Caddy edge: Caddy keeps TLS, WAF, edge rate
limiting and SPA serving; APISIX owns API-plane concerns (consumers,
per-route limits, request-id, metrics, consistent error envelopes).

Files:

| File | Purpose |
|---|---|
| `deploy/apisix/config.yaml` | Node config: standalone data plane (Admin API off — see §3), prometheus export |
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
| `mojaloop-hub-fspiop` | `/api/v1/mojaloop/` `parties/*`, `quotes`, `transfers`, `transfers/*`, `bulkTransfers`, `bulkTransfers/*`, `transactionRequests`, `transactionRequests/*` | GET/POST/PUT | `member-svc:8096` | Hub-facing FSPIOP callbacks, JWS-verified app-side (docs/MOJALOOP.md); limit-req 5 r/s burst 10. |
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
the consumer keys to the ESO contract when live.
Behaviour when unset: APISIX uses the literal `$ENV://...` string as the
key (fail-closed — unguessable) and logs a resolve error. Vault/AWS/GCP
secret managers are also supported via the `secrets:` resource
(`$secret://vault/...`) if the platform later adopts one.

Call pattern: `POST /api/v1/webhooks/payroll/... -H 'apikey: <key>'`.

Admin surface: **none in this mode.** File-driven standalone requires
`role: data_plane` + `role_data_plane.config_provider: yaml`, and APISIX
hard-forces `apisix.enable_admin=false` under that role — the `:9180`
listener is never created (verified live, §8). If a debugging Admin API
is ever needed, the alternative is the *API-driven* standalone mode
(`role: traditional` + `role_traditional.config_provider: yaml`), which
starts with an **empty** route table, ignores `apisix.yaml` entirely,
and is configured only via `PUT /apisix/admin/configs` — i.e. it trades
away the file hot-reload ops model (§5) for the API. We choose the file.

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
  changes **only if the file ends with `#END`** — verified live (§8), and
  statically gated by `scripts/validate-apisix.py` (see §8.4). k8s:
  projected-Volume sync lags ~1 min; roll the Deployment for immediate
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
   the trusted XFF chain, not the Caddy pod IP. Verified live (§8.2 T8):
   a spoofed `X-Forwarded-For` from a trusted address gets its own
   limit-req bucket.
3. **Partner route is a seam**: `/api/v1/webhooks/payroll/*` has no backend
   handler yet (member-svc 404s unknown paths); it exists to pin the
   credential model and is documented as an example.
4. **Standalone over etcd**: simplest production-viable for this platform
   (no new stateful dependency — NFR-11 on-prem parity); upgrade path in §5.

## 8. Live verification (APISIX 3.16.0)

The standalone config was run **for real** against APISIX 3.16.0
(`Server: APISIX/3.16.0`, openresty/1.27.1.2, official
`apisix_3.16.0-0_amd64.deb` from `repos.apiseven.com`, SHA256-verified,
extracted rootless with `dpkg-deb -x`). Both stub upstreams were local
Python HTTP servers; upstream node hostnames were the only substitution
(`api-gateway:8080`→`127.0.0.1:18080`, `member-svc:8096`→`127.0.0.1:18096`,
exactly what compose DNS provides in deployment).

### 8.1 Reproduce

```sh
# 1. fetch + verify + extract the official deb (no root needed)
curl -LO https://repos.apiseven.com/packages/debian/pool/bullseye/main/a/apisix/apisix_3.16.0-0_amd64.deb
echo b82e76bf546f079babe8017540c64ce2a8c4552d38a3340a3bd367e94799c7b4 apisix_3.16.0-0_amd64.deb | sha256sum -c -
dpkg-deb -x apisix_3.16.0-0_amd64.deb /tmp/apisix-root
# rootless fixups: retarget the absolute openresty symlink, alias the
# Debian-soname libpcre.so.3 to the bundled PCRE1, and point
# LUA_PATH/LD_LIBRARY_PATH at the extracted tree (see commit scripts).

# 2. stage configs (repo files; only node hostnames are rewritten)
cp deploy/apisix/config.yaml  /tmp/apisix-root/usr/local/apisix/conf/config.yaml
sed -e 's/"api-gateway:8080"/"127.0.0.1:18080"/' \
    -e 's/"member-svc:8096"/"127.0.0.1:18096"/' \
    deploy/apisix/apisix.yaml > /tmp/apisix-root/usr/local/apisix/conf/apisix.yaml

# 3. stub upstreams: any path -> 200 JSON echo; ?force_status=NNN -> NNN
python3 stub_upstream.py api-gateway 18080 &
python3 stub_upstream.py member-svc  18096 &

# 4. init + start (dev-mode prefix; consumer keys via env)
PENCOM_RAILS_CONSUMER_KEY=pencom-test-key-456 \
PAYROLL_PARTNER_CONSUMER_KEY=payroll-test-key-789 \
luajit ./apisix/cli/apisix.lua init && openresty -p <prefix> -c conf/nginx.conf
```

### 8.2 Transcript highlights

- **T1 route + request-id** — `POST /api/v1/webhooks/instant-rails` →
  `HTTP 200`, response header `X-Request-Id: 8b88b325-…`, and the stub
  upstream saw the *same* header plus `Host: member-svc`
  (proxy-rewrite) — end-to-end correlation ID proven.
- **T2 catch-all** — `GET /api/v1/members/123` → api-gateway stub, 200,
  `Host: api-gateway`, fresh `X-Request-Id`.
- **T3 longest-match** — `GET /api/v1/mojaloop/parties/MSISDN/12345`
  went straight to member-svc; `GET` on the webhook URI fell through to
  the gateway (methods scoping works).
- **T5 limit-req** — 30 parallel POSTs to the webhook route
  (rate 0.5 r/s, burst 5): exactly **6 × 200, 24 × 429**, body
  `{"error_msg":"{\"error\":\"rate_limited\",\"route\":\"webhook-instant-rails\"}"}`.
- **T6 response-rewrite** — upstream forced 503 → body
  `{"error":"upstream_unavailable","route":"webhook-instant-rails"}`,
  `Content-Type: application/json`, status preserved.
- **T7 key-auth** — payroll route without/with wrong `apikey` → `401`;
  with `apikey: payroll-test-key-789` (from `$ENV://PAYROLL_PARTNER_CONSUMER_KEY`)
  → `200`, consumer label `payroll-partner` visible in metrics.
- **T8 real-ip** — same hammer with a spoofed `X-Forwarded-For` from the
  trusted loopback got its own fresh bucket (6 × 200, 6 × 429).
- **T9 prometheus** — `:9091/apisix/prometheus/metrics` exposes
  `apisix_http_status{code,route,matched_uri,consumer,…}` per route.
- **T10 hot reload** — appending a route to `conf/apisix.yaml` (same
  master PID) was live within ~2 s (`config file … reloaded.` in the
  error log); removing it reverted to the catch-all. Removing `#END`
  produced `missing valid end flag in file …` and the file was **not**
  applied (last-good kept).

### 8.3 Bugs the live run caught (all fixed in this commit)

1. **`limit-req.key` is required** by the APISIX 3.x schema. Without it
   every route was rejected at load time (`property "key" is required`)
   and the data plane served `404 Route Not Found` for everything.
   Fixed with `key: remote_addr` on all five limit-req blocks.
2. **Role semantics**: the config originally claimed a debugging Admin
   API. Under `role: data_plane` APISIX forces `enable_admin=false`
   (never listens on 9180); under `role: traditional` + yaml provider
   the node is *API-driven* — it ignores `apisix.yaml` and starts empty
   (verified: `no config found in shared dict`, all routes 404). The
   config now honestly documents file-driven `data_plane` with no Admin
   API (§3).
3. **`response-rewrite` does not interpolate variables in `body`**
   (headers only) — `"status":$status` was shipped literally. Bodies are
   now static JSON; the status line carries the code.
4. **429 envelope**: `rejected_msg` is wrapped by APISIX as a string
   inside `{"error_msg": ...}` — cosmetic, expected upstream behaviour.

`scripts/validate-apisix.py` encodes 1–3 (plus #END, upstream
resolution, `trusted_addresses`, `$ENV://` consumer keys, overlap, and
gateway-mount coverage) so these regressions fail CI statically.

### 8.4 Static validator

```sh
PYTHONPATH=/mnt/agents/toolchains/pylib/lib/python3.12/site-packages \
  python3 scripts/validate-apisix.py    # exits 0 on the current config
```

Stdlib-only except PyYAML (not vendored). Run it in CI before any
deployment of `deploy/apisix/`; it fails on missing `#END`, undeclared
`upstream_id`, empty `uris`/`methods`, `real-ip` without
`trusted_addresses`, `limit-req` without `key`, `$var` in
response-rewrite bodies, non-`$ENV://` consumer keys, ambiguous URI
overlap, wrong standalone role/`enable_admin` combination, and gateway
mounts in `cmd/api-gateway/main.go` not covered by the route table.

### 8.5 Load test (hey v0.1.4, same live 3.16.0 node)

Same rootless deb as §8.1, same two stub upstreams, `worker_processes
auto` on a 2-CPU box (2 workers). `hey` note: `hey@latest` needs Go ≥1.24;
`go install github.com/rakyll/hey@v0.1.4` built fine on the repo's Go
1.23.4. (Container caveat: `ulimit -n` is capped at 1024 unprivileged —
APISIX warns; with `worker_connections` default this did not bind at the
concurrency levels below.)

**api-via-gateway (configured 1.5 r/s, burst 3)** — `hey -z 60s -c 8`:

- 87 × 200, **999,913 × 429** in 62 s → sustained accepted throughput
  **≈1.40 r/s**, i.e. the configured 1.5 r/s (small startup-token
  discount), rejections served cheap (aggregate p50 0.2 ms, p99 1.1 ms —
  dominated by the fast 429 path).

**webhook-instant-rails (configured 0.5 r/s, burst 5)** — two runs:

- `hey -z 60s -c 4` (concurrency ≤ burst): 35 × 200 in 68 s ≈ **0.51 r/s,
  zero 429s**. limit-req runs in *delay* mode here (no `nodelay`), so
  requests inside the burst budget are queued and slowed (observed mean
  ≈7 s at the self-limited rate) rather than rejected.
- `hey -z 45s -c 12` (concurrency > burst): 29 × 200 in 54 s ≈ **0.54 r/s**
  + **780,937 × 429** — once the delay budget (burst/rate) is exceeded,
  overflow is rejected with the documented
  `{"error_msg":"{\"error\":\"rate_limited\",…}"}` envelope.

So under sustained load the 429/200 split **stabilizes at the configured
rate** on both routes; overload is shed, not queued unboundedly.

**Per-worker caveat — confirmed (and narrowed).** §5 documents that
limit-req counters are per APISIX *replica*. This run shows they are NOT
per nginx worker: with 2 workers the effective accepted rate was ≈1× the
configured rate (1.4 r/s and 0.51 r/s), not 2×. The shared-dict bucket is
node-wide; the only multiplier to plan for is replica count (as §5 says).

**Under-limit 200-path latency** — `hey -z 30s -c 1 -q 1` (1 r/s, under
the limit): 30/30 × 200, p50 = 1.0 ms, p95 = 2.4 ms end-to-end through
APISIX to the loopback stub. Nothing in the platform path (route match,
real-ip, limit-req, request-id, proxy-rewrite) costs measurable latency at
this scale.

**Cross-cutting under load**: `X-Request-Id` present on 200s, on 429s
(sampled: `HTTP/1.1 429 … X-Request-Id: 9e889803-…`), and on the injected
503 envelope; 503 injection mid-run kept the uniform
`{"error":"upstream_unavailable",…}` body with status preserved and
`X-APISIX-Upstream-Status: 503`. Prometheus (:9091) split the traffic
per route as expected — e.g. `apisix_http_status{code="429",
route="api-via-gateway"} 1041073`,
`apisix_http_status{code="200",route="webhook-instant-rails"} 65`,
`apisix_http_status{code="503",route="webhook-instant-rails"} 1`.

---

## 9. Wave 31 — performance review + upstream keepalive (static; not live-re-run)

Route/plugin table was reviewed for wasted per-request work. Findings
and actions:

- **Upstream keepalive pools — ADDED.** Both upstreams (`api-gateway`,
  `member-svc`) previously had no `keepalive_pool`, so every proxied
  request paid a fresh TCP connect to the backend (connect latency +
  TIME_WAIT churn on the hot `/api/*` path). Both now carry
  `keepalive_pool: {size: 64, idle_timeout: 60, requests: 1000}`
  (per worker process; recycles connections after 1000 requests to stay
  clear of backend keep-alive limits). Static change — the latency
  effect (one connect handshake removed per pooled request) was not
  re-measured live this wave; §8.5's p50≈1 ms under-limit path was
  measured WITHOUT pooling, so pooled numbers should improve modestly.
- **Prometheus plugin — kept, low waste.** It runs once globally
  (`global_rules`, §4) with default label set (no `prefer_name` bloat);
  per-request cost is a shared-dict counter increment. No change.
- **response-rewrite — kept.** It is attached to 4 routes but gated on
  `vars: status >= 500`, so its body rewrite runs only on upstream
  errors; the healthy path pays one status compare. No cheaper native
  mechanism exists for the uniform error envelope. No change.
- **Radix tree route count — fine.** 5 routes (2 exact + 3 prefix
  families) against 88 gateway mounts; matching cost is negligible at
  this cardinality and exact routes win over the `/api/*` catch-all by
  longest-match as designed.
- **Consumer count — 2** (`pencom-rails`, `payroll-partner`), both
  key-auth with `$ENV://` keys; matches the single key-auth route
  (`partner-payroll-webhooks`).

`scripts/validate-apisix.py` gained three checks (11–13), all
negative-tested (each one temporarily broken config fails the validator,
restored config passes, 88-mount coverage still green):

11. every upstream declares a positive `keepalive_pool`
    (`size`/`idle_timeout`/`requests`);
12. no duplicate YAML keys anywhere in `apisix.yaml` — catches a
    duplicated plugin name inside one route's `plugins` map, which
    PyYAML otherwise silently resolves last-wins (duplicate key now
    fails with the file line);
13. key-auth consistency — a route enabling `key-auth` with zero
    declared consumers fails (every request would 401); consumers
    without key-auth warn, key-auth consumers without a key fail.

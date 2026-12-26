# CADDY.md — Caddy edge for PFAEngine

Caddy is the platform's public edge: automatic TLS, reverse proxy, edge
rate limiting, and carrier seams for WAF (open-appsec) and staff SSO
(Keycloak OIDC forward-auth). It fronts the existing Go `api-gateway`,
which keeps ownership of authentication and identity-header rewriting.

Files:

| File | Purpose |
|---|---|
| `deploy/caddy/Caddyfile` | Edge config (validated with `caddy validate`) |
| `deploy/caddy/Dockerfile` | Multi-stage build: stock caddy + rate-limit module, optional WAF |
| `deploy/docker-compose.yml` (`caddy` service) | Local/prod-equivalent stack |
| `deploy/k8s/caddy.yaml` | ConfigMap + Deployment (2 replicas) + LoadBalancer Service + HPA |

## 1. What Caddy adds to this platform

- **Automatic HTTPS** — one-line ACME (Let's Encrypt by default; Caddy's
  internal CA when `DOMAIN=localhost`, or an internal ACME server such as
  step-ca/smallstep via `acme_ca` for the on-prem/regulated profile that
  must not depend on a public CA — NFR-11). This retires the hand-rolled
  dev-cert flow in `scripts/gen-dev-certs.sh` at the edge (the gateway's
  own TLS, `docs/TLS.md`, still applies hop-by-hop).
- **Edge rate limiting** — `github.com/mholt/caddy-ratelimit` sliding-window
  zones keyed by client IP, replacing the `nginx.ingress.../limit-rps`
  annotation in `deploy/k8s/ingress.yaml` with explicit, reviewable policy.
- **WAF carrier** — community module `github.com/580132/caddy-openappsec`
  lets Caddy act as an open-appsec attachment (see §2.2).
- **OIDC forward-auth seam** — `forward_auth` for staff SSO via Keycloak
  (see §2.3), without touching the in-house authn used by the APIs.
- **Single edge** — one Caddyfile replaces hand-rolled ingress annotations
  (TLS, rate limits, header policy, webhook fan-out) with config that is
  short enough to review in a PenCom audit. Compared to adopting APISIX as
  the *edge*, Caddy is ~100 lines of declarative config vs. an etcd-backed
  control plane; see §2.1 for where APISIX still fits.
- **Honest client IP (PenCom digitalisation circular)** —
  `trusted_proxies` + default `X-Forwarded-For` appending preserve the real
  client IP end-to-end; the edge never strips `X-Forwarded-For`/`X-Real-IP`.

## 2. Integration architecture

```
client ──TLS──▶ Caddy ─┬─ /api/* ──▶ APISIX:9080 ─┬─▶ api-gateway:8080 ─▶ member-svc & co.
(80/443)               │ (ALL API traffic)        ├─▶ member-svc:8096 (vendor webhooks /
                       │                          │    USSD — gateway bypass preserved)
                       ├─ /staff/* ── file_server ──────▶ staff-portal dist/ (SPA fallback)
                       └─ /* ─────── file_server ──────▶ member-pwa dist/   (SPA fallback)
```

### 2.1 Caddy ↔ APISIX

Both are L7 gateways, so the overlap is deliberately partitioned — and
**APISIX is adopted** as the API-management plane *behind* this edge:
Caddy owns TLS termination, WAF, edge rate limiting and SPA serving;
APISIX (standalone, `deploy/apisix/`, `deploy/k8s/apisix.yaml`) owns
consumers, per-route limits, request-id and API metrics. **Caddy remains
the only published ingress; APISIX is internal-only** (`apisix:9080`,
no host ports / ClusterIP). All `/api/*` traffic — including the vendor
webhook routes that bypass the gateway — transits APISIX, which re-fans
webhooks to `member-svc:8096` (topology preserved, observability gained).
Full architecture, route table, consumer model and ops: **docs/APISIX.md**.
Note open-appsec officially supports APISIX (and Kong/Envoy/NGINX), so WAF
enforcement could later move in-process at the API plane while Caddy
remains the thin TLS edge.

### 2.2 Caddy ↔ open-appsec

open-appsec officially ships attachments for NGINX, Kong, Envoy and APISIX
— **not Caddy**. Options, in order of preference for this platform:

1. **Community module** `github.com/580132/caddy-openappsec` — a Caddy
   HTTP handler that speaks the open-appsec attachment protocol (shm
   transport on Linux, `family_name caddy`, `mode prevent`). Build with
   `CADDY_WITH_OPENAPPSEC=true` (compose) / `--build-arg WITH_OPENAPPSEC=true`
   (docker), run the agent (`ghcr.io/openappsec/agent`) with shared IPC,
   then uncomment the `openappsec` block in the Caddyfile. Starts with
   `fail_open true` — see §4.3 before flipping to fail-closed.
2. **NGINX sidecar** — run the officially-supported open-appsec NGINX
   attachment as a sidecar *behind* Caddy (`reverse_proxy nginx-waf:8080`).
   Extra hop, fully supported attachment.
3. **Coraza (OWASP CRS)** — the `coraza/caddy-coraza` plugin embeds a
   signature WAF directly in Caddy. Different detection model
   (signatures vs. open-appsec's ML); viable if the community attachment
   proves unstable.

### 2.3 Caddy ↔ Keycloak (staff SSO seam — DOCUMENTED OPTIONAL)

In-house authn (HMAC identity headers reified at the gateway) stays the
primary and only REQUIRED mechanism. The Caddyfile ships a **commented,
documented-optional** `forward_auth` block for `/staff/*` targeting
oauth2-proxy backed by the compose `keycloak` service.

What is now real (Keycloak wave — see docs/KEYCLOAK.md for the full
architecture):

- The compose `keycloak` service imports the **staff realm** on first
  boot (`deploy/keycloak/realm-staff.json`, `--import-realm`): client
  `pfaengine-staff` (the accepted `aud`), realm roles TENANT_ADMIN,
  ADMIN, OPS, COMPLIANCE, STAFF, AUDITOR, and a bootstrap user.
- The Go side accepts Keycloak RS256 bearer tokens as an ALTERNATIVE
  issuer when `KEYCLOAK_ISSUER`/`KEYCLOAK_AUDIENCE` are set on the
  identity service (`internal/keycloak`) — fail-closed, JWKS-cached.

To enable the edge SSO gate:

1. `docker compose up -d keycloak` (realm imports automatically;
   bootstrap admin `bootstrap.admin` / `ChangeMe!123` — password reset is
   forced on first login; see docs/KEYCLOAK.md §Operations).
2. Add an `oauth2-proxy` service (`quay.io/oauth2-proxy/oauth2-proxy`),
   `--provider=keycloak-oidc`, `--oidc-issuer-url=http://keycloak:8080/realms/staff`,
   `--client-id=pfaengine-staff`, `--client-secret` from `.env` (rotate
   the imported placeholder — never commit the real secret),
   `--reverse-proxy=true`, `--upstream=static://202`, cookie secret from
   `.env`.
3. Uncomment the `forward_auth` block in `deploy/caddy/Caddyfile`
   (`oauth2-proxy:4180`, `copy_headers X-Auth-Request-User ...`) and reload.
4. Staff APIs remain claims-gated app-side; forward-auth is a UX/SSO
   gate, not an authorization boundary.

### 2.4 Caddy ↔ api-gateway (defense in depth)

- Caddy terminates TLS; traffic to `api-gateway:8080` is plain HTTP on the
  compose/pod network (gateway TLS per `docs/TLS.md` can be re-enabled for
  mTLS hop-by-hop later).
- The gateway strips/rewrites client-supplied identity headers and reifies
  them from the HMAC token (`cmd/api-gateway/edge.go`). **Caddy strips the
  same headers at the edge** (`request_header -X-Actor ...`) so forged
  identity headers can never ride through APISIX onto the member-svc webhook
  routes, which bypass the gateway by design (vendor gateways POST to fixed
  public paths; HMAC is verified app-side, fail-closed).
- Body cap: edge `request_body max_size 15728640` (15 MiB) matches the
  platform `httpsrv.MaxBody` middleware — oversized uploads die at the edge
  with 413.

## 3. Migration path from the k8s ingress

`deploy/k8s/ingress.yaml` (NGINX class + cert-manager placeholders) is the
current edge. To adopt `deploy/k8s/caddy.yaml`:

1. **Shadow**: apply `caddy.yaml` (and `apisix.yaml` — it is now in the
   `/api` serving path, docs/APISIX.md) alongside the Ingress. Set the real
   `DOMAIN`; point a *test* DNS name at the new LoadBalancer IP so the ACME
   challenge passes. Verify `GET /api/...`, both webhook routes, SPA loads,
   and security headers (`curl -sD-`).
2. **Cut over**: move the production DNS record to the Caddy LoadBalancer.
   Rate-limit policy moves from the `nginx.ingress.../limit-rps: 50`
   annotation to the Caddyfile zones (public `/api`: 100/min/IP here vs.
   the flat 50 rps global before — tighten only after observing real
   traffic in the Caddy metrics).
3. **Retire**: delete the Ingress. Keep cert-manager only if other
   namespaces need it; Caddy manages its own certs (in k8s, back them with
   an RWX volume or a Caddy storage module — the shipped `emptyDir` loses
   ACME state on reschedule and can hit Let's Encrypt duplicate-cert limits
   under pod churn).
4. **Rollback**: repoint DNS back to the ingress controller Service; nothing
   else changes — the app tier is untouched.

Network policy note: `deploy/k8s/cilium/` opens `member-svc:8096` and
`notification:8089` to the ingress-controller namespace; replicate the
allows for the new chain before cutover — `app: caddy` → `apisix:9080`,
and `app: apisix` → `api-gateway:8080` + `member-svc:8096`.

## 4. Operations

### 4.1 Certificates

- Renewal is automatic (Caddy renews at ~2/3 of cert lifetime); certs and
  the ACME account live in `caddy_data` (`/data`) — include that volume in
  host backups. `DOMAIN=localhost` uses the internal CA (dev only; browsers
  will warn unless Caddy's root is trusted).
- `TLS_EMAIL` registers the ACME account (expiration notices). Placeholder
  default in the Caddyfile; set the real ops mailbox in `.env`.
- Internal CA option: `acme_ca https://step-ca.internal/acme/acme/directory`
  in the site's `tls` block for the fully on-prem profile.

### 4.2 Config changes / reload

- `caddy validate --config deploy/caddy/Caddyfile --adapter caddyfile`
  (CI gate; this file was validated against a caddy v2.11.4 +
  caddy-ratelimit build).
- Zero-downtime reload: `docker compose exec caddy caddy reload --config
  /etc/caddy/Caddyfile` (or push to the admin API on `:2019`). Rate-limit
  zone state survives reloads (module feature).
- `caddy fmt --overwrite` keeps the file canonical (run it in CI too).

### 4.3 Failure modes (explicit)

| Component | Posture | Behaviour |
|---|---|---|
| TLS/ACME | **fail-closed** | No cert, no site — Caddy never serves an invalid-cert site silently. Renewal failures surface in logs/metrics well before expiry. |
| WAF (open-appsec) | **fail-open initially** | `fail_open true`: if the engine is unreachable, requests pass. Flip to `false` only after a learn/detect bake-in with false-positive review — a fail-closed WAF that blocks member traffic is an availability incident (NFR-01). |
| Rate limiter | fail-closed per zone | Excess traffic gets 429 + `Retry-After`; zones never fail silently open. k8s: zones are per-pod, so effective global limits scale with replicas — use the module's `distributed` mode (shared storage) if strict global limits are required. |
| forward_auth | fail-closed | If oauth2-proxy is down, `/staff/*` returns 5xx rather than bypassing SSO. |

### 4.4 Observability

- Prometheus: global `metrics` exposes Caddy + reverse-proxy + rate-limit
  metrics on the admin endpoint (`:2019/metrics`, localhost-only). Scrape
  via a pod sidecar or `AdminConfig` listen change; feed Grafana
  (`deploy/grafana/`, `docs/OBSERVABILITY.md`).
- Watch: cert expiry (`caddy_certificate_expiry_timestamp`), 4xx/5xx ratio
  by route, `rate_limit` 429 counts (sudden drops can mean the zone
  silently stopped matching after a bad reload).
- Logs: structured JSON access logs to stdout (compose `docker logs`,
  k8s log pipeline); source IP in logs is trust-aware thanks to
  `trusted_proxies` — required for PenCom IP/device audit.

## 5. Assumptions & deviations (read before production)

1. **SPAs are bind-mounted, not containerized.** Compose/k8s run no
   staff-portal/member-pwa services today, so Caddy serves the built Vite
   `dist/` read-only. Build first: `cd apps/staff-portal && npm run build`,
   `cd apps/member-pwa && npm run build`. When frontend containers exist,
   swap `file_server` for `reverse_proxy <svc>` (commented in the
   Caddyfile).
2. **staff-portal base path.** It is served at `/staff/`; build it with
   `vite build --base=/staff/` (or set `base: '/staff/'` in
   `apps/staff-portal/vite.config.ts`) or asset URLs will 404.
3. **HSTS preload is off.** `max-age=31536000` only. Submit to the preload
   list (adds `; preload`) only after every subdomain of the apex is
   verified HTTPS-only — preload is effectively irreversible.
4. **CSP is pragmatic.** `style-src 'self' 'unsafe-inline'` tolerates the
   inline styles the Vite builds inject; tighten to nonces/hashes after a
   bundle audit. `connect-src 'self'` assumes same-origin `/api` — widen
   explicitly if a separate API origin is introduced.
5. **Employer portal** (`employer-portal:8091`) is not routed at the edge;
   it is reached through the gateway `/api` surface like other services.
   Add a `handle /employer/*` route if it grows a browser surface.

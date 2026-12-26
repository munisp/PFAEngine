# OPENAPPSEC — open-appsec WAF at the Caddy edge (opt-in)

Status: **wired, opt-in, statically validated — NOT yet run live** (see
[Honest gaps](#honest-gaps)). Everything is off by default: the stock caddy
build carries no WAF module, the Caddyfile attachment block is commented,
and the agent service sits behind compose profile `waf`.

Components:

| Piece | Where | What |
|---|---|---|
| Attachment | `github.com/580132/caddy-openappsec`, compiled into caddy via `WITH_OPENAPPSEC=true` (`deploy/caddy/Dockerfile`) | Caddy HTTP handler that forwards each `/api/*` request to the engine for a verdict (ACCEPT/DROP/INJECT) |
| Engine (agent) | `ghcr.io/openappsec/agent:1.1.31` (pinned tag+digest, `--no-upgrade`), compose service `openappsec-agent`, profile `waf` | open-appsec nano agent: ML contextual engine (web-attacks practice) + snort signature practice |
| Policy | `deploy/openappsec/local_policy.yaml` (v1beta1) | Local declarative policy: detect-learn ladder, API-tuned practice, webhook-signature exception |
| Attachment config | `deploy/caddy/Caddyfile` (`handle /api/*`, uncomment-ready) | `engine { transport shm; family_name caddy }`, `mode prevent`, `fail_open true` |

## Architecture

```
client ──TLS──► caddy (handle /api/*)
                    │  openappsec handler (attachment)
                    │     │  shm transport: shared /dev/shm
                    │     ▼
                    │  open-appsec agent (profile `waf`)
                    │     · registration socket  /dev/shm/check-point/cp-nano-attachment-registration
                    │     · keep-alive socket    /dev/shm/check-point/cp-nano-attachment-registration-expiration-socket
                    │     · verdict socket       /dev/shm/check-point/cp-nano-http-transaction-handler
                    │     · ring queues          /dev/shm/__cp_nano_<family>_<worker>_shared_memory_*
                    │     · policy: /ext/appsec/local_policy.yaml (autoPolicyLoad)
                    ▼  verdict (ACCEPT / DROP / INJECT)
                rate_limit ──► reverse_proxy apisix:9080
```

The attachment↔engine transport is **linux shared memory, not the
network**. Both containers must see the same `/dev/shm`. Compose wiring:
`caddy` is `ipc: shareable`; `openappsec-agent` joins it with
`ipc: service:caddy`. This is deliberately NOT the module docs' `ipc:
host` recipe — the host IPC namespace is never exposed to the edge, and
`ipc: shareable` is a no-op for caddy when the `waf` profile is off (so
the default stack is bit-for-bit unaffected).

`family_name caddy` names the ring queues the agent creates; it must be
unique per caddy instance on a host.

## The learn → detect → prevent ladder (and fail-open)

Two independent mode switches — do not conflate them:

1. **Attachment `mode`** (`deploy/caddy/Caddyfile`): `prevent` = enforce
   engine verdicts. Ships as `prevent` so the ladder below is a
   **policy-only flip** (autoPolicyLoad re-applies the file in ~30 s; no
   caddy rebuild or reload).
2. **Policy mode** (`deploy/openappsec/local_policy.yaml`,
   `policies.default.mode` + every `override-mode`): the real ladder.
   Ships as **`detect-learn`** — the engine inspects everything, logs
   what it *would* prevent, and always returns ACCEPT. Nothing can block
   members while learning.

And a third, orthogonal switch:

3. **Attachment `fail_open true`** — if the agent is down or the shm
   transport breaks, traffic passes uninspected. Availability over
   inspection (NFR-01: a fail-closed WAF blocking member traffic is an
   availability incident). Flip to `false` only per
   [§Fail-closed flip](#fail-closed-flip-fail_open-false).

## Policy walkthrough (`deploy/openappsec/local_policy.yaml`)

v1beta1 (stable schema; v1beta2 is beta upstream). Cross-checked against
the upstream parser (`components/security_apps/local_policy_mgmt_gen` in
openappsec/openappsec) and the shipped `config/linux/latest/*` defaults.

- **Scope**: the attachment only wraps `handle /api/*`, so the policy
  governs JSON API traffic exclusively; the static SPAs never reach the
  engine. `specific-rules` is intentionally empty until a second asset
  class is added.
- **`web-attacks` practice** (ML contextual engine):
  `minimum-confidence: high` (not the shipped default `critical`) so the
  learn/detect phase surfaces medium-high-confidence would-be-hits — the
  false-positive runbook needs that data. `max-body-size-kb: 15360`
  matches the edge `request_body.max_size 15728640` (15 MiB) exactly;
  URL/header caps (8/16 KiB) are tighter than upstream defaults because
  the platform's own middleware rejects earlier
  (`internal/httpsrv/middleware.go`). `error-disclosure: detect` from day
  one (leaked stack traces are findings, not noise). CSRF and
  open-redirect stay inactive (bearer-token JSON API; no cookie sessions,
  no redirect flows).
- **`snort-signatures` practice**: bundled signature set (empty
  `configmap`/`files`), covering SQLi/XSS/path-traversal/Log4Shell-class
  patterns; `override-mode` rides the policy ladder.
- **`anti-bot`**: wired but inert — JS challenges are meaningless against
  JSON API clients.
- **Webhook exception** `pfaengine-webhook-signature-fields`
  (`action: skip`, url `/api/v1/webhooks/`, params
  `X-InstantRail-Signature`/`signature`/`sig`): the G9 instant-rail
  callbacks carry `sha256=<64-hex>` HMAC headers and high-entropy payment
  payloads — classic snort/ML false-positive fuel. Authenticity is
  enforced **app-side, fail-closed**
  (`cmd/member-svc/routes_webhooks.go`: unsigned/mis-signed → 401,
  unset secret → 503, replay → no-op), so skipping WAF inspection of
  these fields removes zero real protection. Scope is narrow: only the
  signature parameters on the webhook URL family; the rest of the
  request is still inspected.
- **Logging**: stdout JSON, `cloud: false` (standalone, no SaaS WebUI),
  detect+prevent events on, `url-path`/`url-query` on for triage,
  `http-headers`/`request-body` **off** — payloads carry member PII
  (PenCom data minimisation). Flip temporarily only during an active FP
  investigation.

## Enable (3 steps)

```sh
# 1. Build caddy with the module (needs the Go module proxy reachable for
#    github.com/580132/caddy-openappsec — see Honest gaps):
CADDY_WITH_OPENAPPSEC=true docker compose --profile waf build caddy

# 2. Uncomment the openappsec { ... } block in deploy/caddy/Caddyfile
#    (inside handle /api/*).

# 3. Start the edge + agent:
docker compose --profile waf up -d
```

Verify:

```sh
docker compose --profile waf logs openappsec-agent     # registration, no isCorruptedShmem
docker compose --profile waf exec openappsec-agent open-appsec-ctl --status
docker compose exec caddy ls /dev/shm/check-point/     # the three signal sockets
# detect-mode probe (logged, NOT blocked while detect-learn):
curl -k "https://localhost/api/v1/transfers?q=%27%20OR%20%271%27%3D%271"
docker compose --profile waf exec openappsec-agent open-appsec-ctl --view-logs | head
```

## False-positive runbook

1. **Read the detect logs** (they exist even before prevention):
   `docker compose --profile waf exec openappsec-agent open-appsec-ctl
   --view-logs` (or `/var/log/nano_agent` on the `appsec_logs` volume).
   Each event names the protection, the parameter, and the URL.
2. **Confirm it's a real FP** against the API contract (e.g. a legit
   free-text field hitting an XSS signature), not an attack you hadn't
   seen.
3. **Add a NARROW exception** in `deploy/openappsec/local_policy.yaml`:
   match `url` + `paramName` (and `protectionName` if one signature is
   the offender), `action: skip`, with a `comment:` stating WHY (see the
   webhook exception for the required justification pattern — never
   skip a whole URL family to silence noise).
4. **Apply**: autoPolicyLoad picks it up in ~30 s, or
   `docker compose --profile waf exec openappsec-agent open-appsec-ctl
   --apply-policy`.
5. **Observe** one full traffic cycle; only then consider tightening
   elsewhere. Revert by removing the exception — the policy is in git.

## Promote to prevent (bake-in gate)

Promote `detect-learn` → `prevent-learn` (policy mode + every
`override-mode` — `grep -n detect-learn deploy/openappsec/local_policy.yaml`)
ONLY when ALL hold:

- ≥ 1 full release cycle (≥ 2 weeks recommended) in detect-learn with
  production-representative traffic;
- every detect event triaged: either a real attack (good) or an FP with
  a merged narrow exception;
- zero unexplained detect events in the trailing week;
- rollback drill rehearsed: demote back to detect-learn via the same
  file (autoPolicyLoad) — takes ~30 s, no caddy restart.

## Fail-closed flip (`fail_open false`)

Only after prevent-learn has run ≥ 1 full release cycle with zero
unexplained blocks AND the agent has restart-on-fail coverage
(`restart: unless-stopped` ships; add orchestrator alerts on agent
liveness first). Flip in `deploy/caddy/Caddyfile`, `caddy reload`.
**Rollback**: `fail_open true` + reload — immediate. Record both flips
in the change log; a fail-closed WAF blocking member traffic is an
NFR-01 availability incident.

## Version pinning

- Agent: `ghcr.io/openappsec/agent:1.1.31@sha256:e101ff04…c669`
  (amd64 manifest digest resolved via the ghcr registry API,
  2026-12-26) + `--no-upgrade`. Never `:latest`: upstream has shipped
  shared-memory protocol revisions on `:latest` that break every
  attachment (`isCorruptedShmem` — see the caddy-openappsec module's
  `docs/real-agent-deployment.md`).
- Module: `github.com/580132/caddy-openappsec` (caddy v2.11.4 in its
  go.mod — why `CADDY_VERSION` is pinned at 2.11.4 in
  `deploy/caddy/Dockerfile`).

## Honest gaps

- **Never run live in this sandbox** (no docker daemon): the agent image,
  the shm transport, and the policy load are **not** live-verified here.
  What IS verified statically: `local_policy.yaml` parses
  (`yaml.safe_load_all`), all policy name cross-references resolve, modes
  match the v1beta1 enum, the schema matches the upstream parser
  (`local_policy_mgmt_gen/exceptions_section.cc` — flat exception
  objects: `name` + `action` + match keys), the compose file parses and
  the profile/IPC wiring is internally consistent, and the Caddyfile
  braces balance. **Queued for a live run** on a docker host: the
  3-step enable above, registration check, detect-mode SQLi probe.
- **Agent tag drift**: the caddy-openappsec module docs recommend agent
  `1.1.33`, but ghcr's newest stable tag is `1.1.31` (2026-12-26);
  `1.1.33` does not exist there yet. We pin `1.1.31`. The shm protocol
  compatibility of `1.1.31` against THIS module revision is therefore
  unverified — the live run must watch for `isCorruptedShmem` and, if it
  appears, downgrade per the module docs' guidance.
- **Module fetch quirk**: `github.com/580132/caddy-openappsec` 404s on
  the GitHub web/API unauthenticated, but resolves fine via the Go
  module proxy (`proxy.golang.org .../@latest` →
  v0.0.0-20260807192614-a19e0081c428) and pkg.go.dev. The xcaddy build
  uses the proxy, so the build works; `goproxy.cn` (a mirror) does NOT
  carry it — use the default GOPROXY for the WAF build.
- **k8s not covered**: compose only. The k8s manifests
  (`deploy/k8s/caddy.yaml`) would need the same two-container IPC
  topology (shareProcessNamespace or a shared /dev/shm emptyDir) — left
  as follow-up.
- **v1beta2 not used**: the richer v1beta2 schema (access-control
  practices, rate limiting, structured exception conditions) is beta;
  the policy uses stable v1beta1. Re-evaluate when v1beta2 graduates.

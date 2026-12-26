# PRODUCTION-READINESS — final scorecard (Wave 28)

This is the current, authoritative component scorecard. It supersedes the
Wave-17 review ([docs/INFRA-TUNING.md](INFRA-TUNING.md)) and the T18
scorecard ([docs/T18-AIML.md](T18-AIML.md)), both preserved as history.
Historical completion accounting lives in
[docs/COMPLETION.md](COMPLETION.md); requirement-level mapping in
[docs/TRACEABILITY.md](TRACEABILITY.md).

Scores are X/10 against *integration maturity in this platform*, not
absolute product quality. The platform's core discipline is honesty about
**how** each claim was verified, so every component is assigned to exactly
one of three tiers:

- **LIVE-VERIFIED** — run against the real component/server end-to-end,
  with a transcript checked into this repo.
- **SIMULATOR / HERMETIC-VERIFIED** — verified against a simulator,
  httptest conformance harness, or deterministic test environment; the
  real external counterparty has never been touched.
- **UNRUN / EXTERNAL-ONLY** — wired and fail-closed, but never executed;
  requires an external action (credential, document, host, or account)
  that code cannot produce. Every item in this tier has a runbook
  section in [docs/GO-LIVE.md](GO-LIVE.md).

---

## Tier 1 — LIVE-VERIFIED

| Component | Score | Evidence | Remaining gaps |
|---|---|---|---|
| PostgreSQL (system of record) | **8.5/10** | WORM journal (`0013`/`0017`), reversal-only corrections, tuning file validated live against PG 15.18; HA drill: streaming replication at 5 ms visibility / 0-byte replay lag, crash recovery redo exact to the acknowledged LSN, failover drill RPO=0, RTO ≈ 12.7 s manual ([PG-HA.md](PG-HA.md)) | Automated failover manager (Patroni/repmgr) and read-replica routing (`READ_DATABASE_URL`) land in Wave 28; multi-AZ untested; async-only replication; old-primary rejoin (pg_rewind) needs `wal_log_hints`; no soak |
| Temporal (durable workflows) | **9.5/10** | All workflows exercised live against a real Temporal server, zero-retry completion, worker kill/restart resume, RTS-SLA breach fail-closed ([TEMPORAL-LIVE.md](TEMPORAL-LIVE.md), [SCHEDULER-WORKFLOWS.md](SCHEDULER-WORKFLOWS.md)) | Scale-out dispatch tuning is ops-level |
| Permify (staff policy plane) | **9.5/10** | Live-verified against Permify v1.7.2 incl. attribute negation; choke-point middleware across member-svc/employer-portal/benefit; per-pack claimsfast payout gate (`benefit_claim:cf-NNNNNN`); role-sync live relationship writes; shadow→enforce staged ([PERMIFY.md](PERMIFY.md)) | Enforce is opt-in per deploy (`PERMIFY_MODE`); in-code dual control remains primary |
| Keycloak (staff OIDC) | **9/10** | Live run against real Keycloak 26.0.8 (sha1-verified download); end-to-end token issuance through identity-svc; live-found mapper bug fixed; in-house HMAC authn remains primary ([KEYCLOAK.md](KEYCLOAK.md)) | Optional alternative issuer; realm IaC/external DB sizing is ops-level |
| APISIX (API plane behind Caddy) | **8/10** | Live verification against APISIX 3.16.0 incl. hot-reload, XFF trust chain, and a `hey` load test ([APISIX.md](APISIX.md) §8) | Admin API off by design; k8s/ESO key delivery per §ops notes |
| Kafka (event backbone, AR-01) | **8.5/10** | Live single-node KRaft 3.8.1; producer tuning verified on the wire (acks=-1, batch, lz4); consumer-group restart behaviour; 3 live-found bugs fixed ([KAFKA-LIVE.md](KAFKA-LIVE.md)) | Live run was single-node; multi-broker cluster drill is ops-level |
| Dapr (optional sidecar) | **8/10** | Adopted Wave 24; live-verified end-to-end with real daprd v1.19.3; fail-soft Noop when `DAPR_HTTP_PORT` unset; never on the money path ([DAPR.md](DAPR.md)) | Optional; k8s annotations need a Dapr-enabled cluster |
| OpenSearch (audit search) | **8/10** | Live end-to-end against 2.19.1: write-through + `GET /v1/audit/search`, tuning keys boot-checked, 5 live-found bugs fixed; `POST /v1/audit/reindex` repairs outage windows (Wave 26, gateway whitelist fix Wave 27) ([OPENSEARCH-LIVE.md](OPENSEARCH-LIVE.md)) | Single node, security disabled (dev profile); no ISM/rollover |
| TigerBeetle (ledger hot path, AC-05 gated) | **8/10** | Real 0.17.0 cluster drills (Wave 26): quorum commits, failover with zero failed writes / zero double-applies, backup-restore, ledger replay parity vs PG shadow; Wave 27: dual-control evidence export live + shortened 20-min soak (132,427 entries, 0 errors, 40/40 parity ticks). **5 of 6 AC-05 capabilities pass** ([TIGERBEETLE.md](TIGERBEETLE.md), `deploy/tb-gate-evidence.json`) | Only the full 72 h soak is outstanding (`TB_SOAK_MINUTES=4320 go run ./cmd/tbsoak`); drills ran 2-of-3 replicas on a 4 GiB sandbox — production rerun on real hosts; boot-time cluster-replay restore is future work. Gate stays fail-closed: `LEDGER_BACKEND` default `postgres` |
| MLflow tracking | verified | Register/promote mirrored to a live tracking server ([MLFLOW.md](MLFLOW.md)) | Compose service never run in-sandbox (no docker) |

## Tier 2 — SIMULATOR / HERMETIC-VERIFIED

| Component | Score | Evidence | Remaining gaps |
|---|---|---|---|
| Mojaloop (DFSP connector) | **6/10** | Full FSPIOP surface (parties/quotes/transfers, bulk, transaction-requests) verified against the in-repo hub simulator `cmd/mojaloop-sim` (`:8099`); settlement through `ledgerswitch` (TigerBeetle-primary in `dual`); idempotent state machine with WORM terminal rows ([MOJALOOP.md](MOJALOOP.md)) | Real hub onboarding is external (DFSP id, JWS key exchange, callback registration, mTLS); consent/ALS account-linking and payer ILP condition generation deferred |
| ML fraud stack (champion v4) | **8/10** | Gated champion/challenger discipline with live serving embeddings: four honest challenger rejections — v5, v6, v6-re-gate, v7 — v4 remains champion ([ML-V7.md](ML-V7.md), [ML-A5-H9.md](ML-A5-H9.md), [ML-A2-A4-EVASION.md](ML-A2-A4-EVASION.md)); device capture landed (migration `0042`, `member_device` registry, `X-Device-ID` header, extract carries `device_id`) | Trained/evaluated on synthetic populations; A5-ring residual is a documented model problem; nightly re-embedding job unwired |
| Vendor adapters (Smile ID, Dojah, Termii, Remita, Africa's Talking, WhatsApp, Paystack, OPay, NIP) | hermetic | Conformance suite recomputes every auth/signature scheme server-side over httptest ([VENDOR-ADAPTERS.md](VENDOR-ADAPTERS.md), `internal/vendors`) | No live vendor call has ever been made; credentials external — [GO-LIVE.md](GO-LIVE.md) §B |
| PenCom rails clients (PenCas, PENCAP, PSSP, RTS, PhotoValidator) | hermetic | Fail-closed clients with envelope/hash discipline; every endpoint layout is **ASSUMED-SPEC** pending PenCom bilaterals ([PENCOM-RAILS.md](PENCOM-RAILS.md), [PAYROLL-PSSP.md](PAYROLL-PSSP.md)) | Bilateral specs external — [GO-LIVE.md](GO-LIVE.md) §A |
| Accrued-rights valuation | hermetic | Deterministic parametric present-value engine with dual-control review; every response flagged `actuarial_review_required` (**ASSUMED-MODEL**) | Qualified-actuary sign-off on assumptions before submission — [GO-LIVE.md](GO-LIVE.md) §A |

## Tier 3 — UNRUN / EXTERNAL-ONLY

| Item | Score | State | Unblocked by |
|---|---|---|---|
| open-appsec WAF | **6/10** | Real v1beta1 policy authored and statically validated (schema cross-checked against the upstream parser); agent + shm transport **never run** — no docker daemon in any wave sandbox ([OPENAPPSEC.md](OPENAPPSEC.md)) | [GO-LIVE.md](GO-LIVE.md) §F — first live run on CI/docker host |
| TigerBeetle 72 h soak | (gates the flip) | Harness ready (`cmd/tbsoak`, `TB_SOAK_MINUTES=4320`); shortened 20-min soak passed; `soak-test-72h` stays `passed: false` in `deploy/tb-gate-evidence.json` | [GO-LIVE.md](GO-LIVE.md) §E |
| Full-stack CI live verification | — | `.github/workflows/live-stack.yml` (Wave 28) runs the openappsec/keycloak/dapr full stack on GitHub-hosted runners with docker; first real run pending | [GO-LIVE.md](GO-LIVE.md) §F |
| Postgres failover manager + read-replica routing | — | HA primitives live-verified; automated promotion (Patroni/repmgr) and `READ_DATABASE_URL` routing land in Wave 28 | [GO-LIVE.md](GO-LIVE.md) §G |
| Apple/Google org store enrollment | — | Release runbook + CI signing path written, untested without real keystores ([APP-STORE-RELEASE.md](APP-STORE-RELEASE.md)) | [GO-LIVE.md](GO-LIVE.md) §C |
| Real Mojaloop hub onboarding | — | See Tier 2 | [GO-LIVE.md](GO-LIVE.md) §D |
| Multi-AZ / network-partition drills | — | All live drills (PG, TB, Kafka) ran on one kernel/disk | Ops environment — [GO-LIVE.md](GO-LIVE.md) §E/§G |

---

## Composite assessment

Weighting the money path and regulatory surface heaviest: the platform is
**production-shaped and production-honest**. The ledger core (Postgres
journal + TigerBeetle shadow behind a fail-closed gate), the workflow
orchestrator, the policy plane, the API plane, the event backbone, and the
audit-search plane are all live-verified with transcripts in this repo.
Nothing on the money path depends on a simulator-verified or unrun
component **in its default configuration** — every external seam fails
closed (`RAIL_UNCONFIGURED`, boot-time gate abort, 503/401 on unsigned
input) rather than silently succeeding.

What stands between this repository and go-live is **not code**: it is the
enumerated set of external actions in [docs/GO-LIVE.md](GO-LIVE.md) —
PenCom bilateral specifications, vendor credentials, store enrollment,
Mojaloop hub onboarding, the TigerBeetle 72 h soak, the first CI
live-stack run, and Postgres operations hardening (failover manager,
read-replica routing).

## Complete remaining-gaps list

1. **PenCom bilateral specifications** — every PenCas/PENCAP/PSSP/RTS/
   PhotoValidator endpoint layout is ASSUMED-SPEC; the accrued valuation
   is an ASSUMED-MODEL pending actuarial review; Smile ID SmartSelfie
   field names are ASSUMED-SPEC. → GO-LIVE §A
2. **Vendor credentials** — all adapters fail closed when unset; no live
   vendor call has ever been made. → GO-LIVE §B
3. **Apple/Google organization enrollment** — D-U-N-S, Play org account,
   Apple Developer Program; signing path untested. → GO-LIVE §C
4. **Real Mojaloop hub onboarding** — DFSP id, JWS keys, callback
   registration, mTLS, ALS consent deferred. → GO-LIVE §D
5. **TigerBeetle full 72 h soak** — the last AC-05 capability; then the
   `LEDGER_BACKEND=dual→tigerbeetle` flip per the gate. → GO-LIVE §E
6. **CI live-stack first run** — openappsec agent, Keycloak, Dapr full
   stack on docker-enabled runners; WAF k8s coverage gap remains.
   → GO-LIVE §F
7. **Postgres operations** — automated failover manager adoption,
   read-replica routing rollout, `wal_log_hints` for pg_rewind,
   synchronous-standby decision, multi-AZ drill. → GO-LIVE §G
8. **OpenSearch production profile** — security plugin + TLS, ISM/rollover
   for daily `audit-*` indices.
9. **ML operations** — nightly re-embedding/snapshot publication job;
   A5-ring residual model work.
10. **TigerBeetle operational hardening** — production-host rerun of all
    drills (2-of-3 replica sandbox caveat), export bundles to object
    storage, boot-time cluster-replay restore.
11. **Store release mechanics** — `package-lock.json` for member-pwa CI
    builds, first local `bubblewrap init` commit, macOS runner for iOS.

# GO-LIVE — external-only runbook (Wave 28)

Everything the platform still needs that **code cannot produce**: regulator
documents, vendor accounts, store enrollment, hub onboarding, and long-wall
operational runs. Each section lists concrete steps, **who executes them**
(role, not a named individual), and **what platform surface each unblocks**.
The companion scorecard is [docs/PRODUCTION-READINESS.md](PRODUCTION-READINESS.md).

Role legend:

| Role | Responsibility |
|---|---|
| **PenCom liaison** | Owns the regulator relationship; requests/receives bilateral specs |
| **Platform ops** | Runs infrastructure, deploys, soak/failover drills |
| **Security lead** | Key custody, webhook secrets, JWS/mTLS material |
| **PFA compliance officer** | Licence evidence, actuarial sign-off chase, store financial declarations |
| **Finance/admin** | Paid accounts (stores, vendors), D-U-N-S, invoicing |
| **Ledger owner** | TigerBeetle gate evidence, `LEDGER_BACKEND` flip decision |

---

## A. PenCom bilateral specifications (ASSUMED-SPEC closure)

### What is ASSUMED today

The codebase carries explicit `ASSUMED-SPEC` / `ASSUMED-MODEL` markers.
Every one is **fail-closed**: absent configuration the routes answer
`503 RAIL_UNCONFIGURED` (or never pass a validation) — never a mock
success. Survey:

| Seam | Where | Assumed surface | Config (fail-closed when unset) |
|---|---|---|---|
| PenCas unified platform client | `internal/pencomrails/pencas.go` | Endpoint paths per op (`REGISTER_RSA`, `RECAPTURE_DATA`, `TRANSFER_REQUEST`, `IDENTITY_FIX`, `DEATH_BENEFIT_APPROVAL` [PRA 2014 s.8(2)], `EMPLOYER_CODE_GEN`, `RESOLVE_MULTIPLE_PIN`, `RESOLVE_MANUAL_NIN`), auth scheme, receipt layout (`receipt_id`/`status`/`envelope_sha256`). Envelope discipline (SHA-256 + record-count) is sound regardless | `PENCAS_URL`, `PENCAS_KEY`, `PENCAS_PFA_CODE` (optional) |
| PenCas photo validation | `internal/pencomrails/photovalidator.go` | `POST /v1/pencas/photo-validations` path, verdict layout (`verdict_id`/`score`/`matched`). Missing verdict fields fail closed | same `PENCAS_*` |
| PENCAP data recapture | `internal/pencomrails/recapture.go` | `POST {BaseURL}/v1/recapture` multipart layout, result polling shapes | `PENCAP_BASE_URL`, `PENCAP_PFA_CODE`, `PENCAP_API_KEY` |
| PSSP schedule submission | `internal/pencomrails/pssp.go` | Submission + status (`QUEUED`/`PROCESSED`/`REJECTED`) wire shapes | `PSSP_BASE_URL`, `PSSP_PFA_CODE`, `PSSP_API_KEY` |
| RTS transfer hub | `internal/pencomrails/rts.go` | `POST {BaseURL}/v1/transfers`, status-poll layouts | `RTS_BASE_URL`, `RTS_PFA_CODE`, `RTS_API_KEY` |
| Smile ID SmartSelfie liveness | `internal/liveness/liveness.go` | `smart-selfie` request/response field names; `0810`/`1012` "verified" codes | `SMILE_ID_PARTNER_ID`, `SMILE_ID_API_KEY` (§B) |
| Accrued-rights valuation | `internal/accrued/` (`ASSUMED-MODEL`) | Parametric present-value model; every API response carries `actuarial_review_required=true`; only dual-control-SUBMITTED runs feed `Outstanding` | none — needs actuary sign-off, not config |

### What to request from PenCom

**Executor: PenCom liaison** (with the compliance officer for the
delegated-approvals items).

1. **PenCas bilateral API specification** — endpoint catalog, auth/key
   issuance for licensed PFAs, receipt schema, envelope/file layouts for
   each operation above, and the sandbox/UAT endpoint. Plug-in point:
   `internal/pencomrails/pencas.go` path constants + receipt structs,
   then set `PENCAS_URL`/`PENCAS_KEY`(/`PENCAS_PFA_CODE`).
2. **Photo-validation verdict schema** (I-Am-Alive circular, eff.
   1 Dec 2026) — plugs into `photovalidator.go`; the fail-closed
   *behaviour* never changes, only paths/field names.
3. **PENCAP recapture file layout + credentials** — plugs into
   `recapture.go`; set `PENCAP_*`.
4. **PSSP integration docs** (schedule submission, error taxonomy) —
   plugs into `pssp.go`; set `PSSP_*`. See [PAYROLL-PSSP.md](PAYROLL-PSSP.md).
5. **RTS hub API spec + onboarding** — plugs into `rts.go`; set `RTS_*`.
6. **Delegated-approvals circular confirmation** — the current list of
   non-delegated approvals (death-benefit / depleted-RSA en-bloc under
   PRA 2014 s.8(2)) the `PENCOM_APPROVAL_REQUIRED` gates encode
   ([PENCOM-RAILS.md](PENCOM-RAILS.md)).
7. **Accrued-rights bond documentation guidance** (COBRA bond / RBBRFA
   parameters) — feeds the actuarial review of the ASSUMED-MODEL inputs;
   **executor: PFA compliance officer engages a qualified actuary**, who
   signs the assumptions before any run is submitted.

### How each answer lands

Each spec arrives → reconcile paths/fields in the one client file → run
that package's tests → set the env triple → the previously 503 routes go
live. No architectural change; the seams were built for exactly this.

---

## B. Vendor credentials

All adapters are constructed by `vendors.FromEnv()` (`internal/vendors/env.go`):
a vendor is live only when its **full** credential set is present; a partial
set disables the adapter and emits a credential-free boot warning
(`Env.Warnings`). With nothing set, behaviour is byte-for-byte the mock
configuration — **fail-closed by construction**. Reference:
[VENDOR-ADAPTERS.md](VENDOR-ADAPTERS.md).

**Executor: platform ops** (account creation with **finance/admin**;
secrets custody with **security lead**).

| Vendor | Exact env vars (from the code) | Signup path | Unblocks | Fail-closed behaviour when unset |
|---|---|---|---|---|
| Smile ID (KYC: NIN/BVN + SmartSelfie liveness) | `SMILE_ID_PARTNER_ID` + `SMILE_ID_API_KEY` (+ optional `SMILE_ID_BASE_URL`; sandbox `https://testapi.smileidentity.com/v1`) | smileidentity.com → dashboard partner account; separate keys per environment | Real NIN/BVN verification (`internal/vendors`, first KYC provider) and live SmartSelfie active-liveness (`internal/liveness`) | KYC falls back to deterministic mock providers; liveness provider is nil (mock/local mode) |
| Dojah (KYC fallback aggregator) | `DOJAH_APP_ID` + `DOJAH_SECRET_KEY` (+ optional `DOJAH_BASE_URL`; sandbox `https://sandbox.dojah.io`) | app.dojah.io signup; fund wallet (live calls billed, 402 on low balance) | Automatic KYC failover inside `kyc.Service` (Smile ID first, Dojah second) | Adapter omitted; single-provider or mock operation |
| Termii (SMS) | `TERMII_API_KEY` (+ optional `TERMII_SENDER_ID` default `PFAEngine`, `TERMII_BASE_URL`) | termii.com account; register sender ID (max 11 chars) | Real SMS for notifications/OTP (`ven.Sender()`) | `notify.MockSender` stays wired |
| Remita (employer remittance/RRR) | `REMITA_MERCHANT_ID` + `REMITA_API_KEY` (+ `REMITA_BASE_URL`; **default is the demo host** — production requires `https://www.remita.net/remita/exapp/api/v1/send/api`) | remita.net merchant onboarding (SystemSpecs) | Live RRR generation/status | Adapter omitted (demo host otherwise) |
| Africa's Talking (USSD/SMS) | `AT_API_KEY` + `AT_USERNAME` (+ optional `AT_SHORT_CODE`, `AT_BASE_URL`; sandbox host `https://api.sandbox.africastalking.com`, username `sandbox`) | account.africastalking.com; short-code provisioning per market | USSD member channel ([USSD.md](USSD.md)) | Adapter omitted |
| WhatsApp (Meta Cloud API) | `WHATSAPP_ACCESS_TOKEN` + `WHATSAPP_PHONE_NUMBER_ID` (+ `WHATSAPP_APP_SECRET` for inbound webhook verification, optional `WHATSAPP_VERIFY_TOKEN`, `WHATSAPP_BASE_URL`) | Meta Business portfolio → developers.facebook.com app → WhatsApp product → permanent system-user token; register message templates (see VENDOR-ADAPTERS.md §6 — `liveness_reminder` must be pre-approved) | WhatsApp member channel ([UX-WHATSAPP.md](UX-WHATSAPP.md)); webhook signature verification | Adapter nil → webhook handlers stay registered but reject everything; unset `WHATSAPP_APP_SECRET` fails closed on inbound |
| Paystack (instant top-up rail) | `PAYSTACK_SECRET_KEY` (+ `PAYSTACK_BASE_URL`) | dashboard.paystack.com business activation | G9 instant VC/PPP top-ups, card rail | Rail not registered; endpoint answers `503 RAIL_UNCONFIGURED` |
| OPay (instant top-up rail, USSD) | `OPAY_MERCHANT_ID` + `OPAY_SECRET_KEY` (+ `OPAY_BASE_URL`) | OPay merchant onboarding (merchant.opayweb.com) | G9 USSD top-up rail | same 503 fail-closed |
| NIP (NIBSS Instant Payment) | `NIP_ACCOUNT_NUMBER` + `NIP_BANK_CODE` (+ `NIP_BANK_NAME`, `NIP_ACCOUNT_NAME`) | **Bank relationship, not self-service**: the PFA's dedicated collection account at its settlement bank; NIBSS participation via that bank | G9 bank-transfer top-up rail (deterministic `session_id` narration matching) | same 503 fail-closed |
| Instant-rail settlement webhooks | `INSTANT_RAIL_WEBHOOK_SECRET` | Agreed per rail during onboarding (shared HMAC secret) | Signed settlement confirmation `POST /api/v1/webhooks/instant-rails` ([RAILS.md](RAILS.md)) | 503 fail-closed; recon flow remains the confirmation fallback |

After credentials land: set vars in `.env`/k8s Secrets (never commit),
boot services, read `LIVE vendors: …` from the boot log (`Env.Summary()`
prints names only), and run one live smoke per vendor against sandbox
before production keys.

---

## C. Apple / Google organization store enrollment

Full detail: [APP-STORE-RELEASE.md](APP-STORE-RELEASE.md) (accounts,
signing, TWA track, Flutter track, CI, review expectations). Because
PFAEngine is white-label, **each deploying PFA needs its own org accounts
and package/bundle id**.

**Executor: finance/admin** (D-U-N-S, payments) with **platform ops**
(technical enrollment) and the **PFA compliance officer** (licence
documents for financial-app declarations).

1. **D-U-N-S number** for the deploying PFA (Dun & Bradstreet; free;
   days–weeks lead time). Required by both org programs.
2. **Google Play Console (organisation)** — $25 one-time; org
   verification needs D-U-N-S + documents. Create as organisation, not
   personal.
3. **Apple Developer Program (organisation)** — $99/yr; D-U-N-S
   required; only needed for the Flutter iOS app.
4. **Ship the PWA as a TWA first** (`apps/member-pwa`): deploy at the
   production HTTPS origin, put the Play app-signing SHA-256 into
   `/.well-known/assetlinks.json` and `twa/twa-manifest.json`, then
   `bubblewrap init/build` per `apps/member-pwa/twa/README.md`; create
   the Play app, upload the AAB to internal track, complete listing +
   Financial features declaration with the PFA's PenCom licence; staged
   rollout 10% → 50% → 100%.
5. **Flutter track** (`apps/member_flutter`): run
   `scripts/flutter-release-scaffold.sh`, replace icons with tenant
   brand assets, `flutter build appbundle --release`; iOS per
   `apps/member_flutter/store/ios/app-store-connect-checklist.md`
   (`NSCameraUsageDescription`, privacy labels, export compliance;
   macOS + Xcode required).
6. **Signing custody**: upload keystore via `keytool` (see runbook §3),
   enrol Play App Signing, add `KEYSTORE_BASE64`/`KEYSTORE_PASSWORD`/
   `KEY_ALIAS`/`KEY_PASSWORD` (+ `PLAY_SERVICE_ACCOUNT_JSON` for
   fastlane) as GitHub Actions secrets — the CI signing path in
   `.github/workflows/release-app.yml` is written but untested until
   real secrets exist.

Unblocks: member PWA→TWA Play listing and the Flutter Android/iOS
releases — the store-presence parity gap vs incumbent PFAs.

### C.1 Device attestation credentials (Wave 30)

The liveness device-attestation seam (`internal/liveness/attest*.go`,
`ATTEST_MODE off|report|require`) is code-complete and hermetically
verified; turning it on for production needs real provider credentials:

1. **Play Integrity (Android)** — a Google Cloud project with the Play
   Integrity API enabled, linked to the Play Console app (org account
   from §C); the app must be uploaded to Play at least once for
   package/signature registration. Server side needs nothing but
   outbound HTTPS (verdict JWT verified against Google's public JWKS).
2. **Apple App Attest (iOS)** — an Apple Developer org membership (§C
   step 3) and the App ID with the **DCAppAttestService** entitlement;
   `rp_id` is `<team_id>.<bundle_id>`. No server credentials needed —
   the attestation object chains to the pinned Apple App Attestation
   root CA shipped in `internal/liveness/attest_apple.go`.
3. **Rollout path** — ship with `ATTEST_MODE=report` (observe the
   attestation-fail rate in the eKYC risk score; weight 40), then
   `ATTEST_MODE=require` once real-device telemetry is clean. `off`
   (default) is byte-compatible with pre-Wave-30 clients.

Unblocks: emulator/farm-resistant liveness evidence on the eKYC money
path; until then the platform relies on challenge-response + device
registry + risk scoring (all live).

---

## D. Real Mojaloop hub onboarding

Current state: the DFSP connector (`internal/mojaloop`) is
simulator-verified against `cmd/mojaloop-sim` (`:8099`); hub mode fails
closed without `MOJALOOP_JWS_PUBLIC_KEY` (boot-time construction error).
Reference: [MOJALOOP.md](MOJALOOP.md) (settlement mapping, security
model, production checklist).

**Executor: platform ops** with the **security lead** (keys) — onboarding
paperwork via the scheme/hub operator.

1. **Scheme application** — apply to the target Mojaloop hub/scheme as a
   DFSP participant; complete their due diligence.
2. **FSP identifier** — receive the provisioned DFSP id →
   `MOJALOOP_DFSP_ID` (carried as `FSPIOP-Source`).
3. **JWS key exchange** — generate our Ed25519 signing keypair; register
   our public key with the hub; set the hub's public key as
   `MOJALOOP_JWS_PUBLIC_KEY` (PEM/base64). Hub mode refuses to boot
   unsigned.
4. **Callback URL registration** — register our FSPIOP endpoints
   (`POST /parties`-family callbacks, `PUT /transfers/{id}`,
   `PUT /bulkTransfers/{id}`, `PUT /transactionRequests/{id}` on
   member-svc) with the hub; verify ingress via the APISIX
   `mojaloop-hub-fspiop` route.
5. **mTLS** — obtain hub-PKI client certificates for the hub connection
   (terminates at the hub ingress).
6. **Scheme-adapter testing** — point `MOJALOOP_HUB_URL` first at the
   hub's test environment and replay the simulator quickstart flows
   ([MOJALOOP.md](MOJALOOP.md) §Simulator quickstart) against the real
   scheme adapter: party lookup → quote → transfer → callback settle and
   abort → reversal; confirm every posting lands via `ledgerswitch`.
7. **Cutover** — set `MOJALOOP_HUB_URL` to production, confirm
   `MOJALOOP_TIMEOUT` against hub SLAs (default 5s), and keep
   `LEDGER_BACKEND=dual` (post-§E) so settlement is TigerBeetle-primary.
   Hub-side party registration for our DFSP id must mirror the
   `mojaloop-hub-clearing:{dfsp}` settlement accounts.

Deferred by design (later scope): ALS consent/OIDC account-linking and
payer-side ILP condition generation (see the coverage matrix in
MOJALOOP.md).

---

## E. TigerBeetle production flip (AC-05 completion)

Gate: `internal/tbgate` — `LEDGER_BACKEND=dual`/`tigerbeetle` **refuses
to boot** until all six capabilities pass with evidence in
`deploy/tb-gate-evidence.json`. Five of six pass today (live drills,
Wave 26/27 — [TIGERBEETLE.md](TIGERBEETLE.md)); only `soak-test-72h` is
outstanding. **Executor: platform ops + ledger owner** (dual control via
the evidence-export flow).

1. **Stand up the production-shaped cluster** — 3 TigerBeetle 0.17.0
   replicas on real hosts (not localhost; the Wave 26/27 drills ran
   2-of-3 replicas on a 4 GiB sandbox with minimized caches and the
   `--development` flag — rerun conditions must not repeat that caveat).
   `TB_ADDRESSES=<3 addresses>`, `TB_CLUSTER_ID` per cluster.
2. **Run the full 72 h soak**:
   ```sh
   TB_ADDRESSES=… TB_SOAK_MINUTES=4320 go run ./cmd/tbsoak
   ```
   The harness is the same one that ran the Wave 27 shortened soak
   (sustained mixed write load, parity ticks via
   `tbgate.LedgerParity` + cluster-native read-backs, mid-soak replica
   restart, final full-account balance sweep). Success contract:
   `write_errors=0, parity_failures=0`.
3. **Record the evidence** — update `deploy/tb-gate-evidence.json`
   `soak-test-72h` → `passed: true` with the run transcript (host
   topology, entry/transfer counts, parity ticks, restarts). Use the
   dual-control export (`POST /api/v1/jobs/tb-evidence-export/request` +
   `/{id}/approve`, approver ≠ requester — 422 `DUAL_CONTROL_VIOLATION`
   on self-approval) so the bundle is hash-pinned to the WORM audit.
4. **Flip** — per [TIGERBEETLE.md](TIGERBEETLE.md) gating:
   `LEDGER_BACKEND=dual` first (TigerBeetle-primary with Postgres shadow;
   watch `POST /api/v1/jobs/tb-parity` stay `status=match` across a full
   payroll cycle), then `LEDGER_BACKEND=tigerbeetle`. `tbgate.Assess`
   keeps boot fail-closed against any capability regression; rollback is
   `LEDGER_BACKEND=postgres` (the shadow journal is byte-for-byte in
   step).
5. **Post-flip ops** — `scripts/backup-tb.sh` (quiesced snapshot +
   journal-replay restore) on schedule; wire export bundles to object
   storage (currently local disk via `TB_EXPORT_DIR`).

---

## F. CI live-stack (open-appsec / Keycloak / Dapr full stack)

`.github/workflows/live-stack.yml` (authored in Wave 28) runs the
full-stack live verification on **GitHub-hosted runners with docker** —
the environment no wave sandbox had. First real run on CI is itself a
go-live item. **Executor: platform ops**.

1. Trigger/review the first `live-stack.yml` run; it boots the compose
   stack and exercises the open-appsec agent, Keycloak, and Dapr paths
   end-to-end.
2. For open-appsec specifically, the run closes the "never run live"
   gap in [OPENAPPSEC.md](OPENAPPSEC.md): build caddy with
   `CADDY_WITH_OPENAPPSEC=true`, start the `waf` profile, confirm agent
   registration (`open-appsec-ctl --status`, no `isCorruptedShmem` —
   the pinned agent 1.1.31 vs the module's documented 1.1.33 drift is
   the thing to watch), and send the detect-mode SQLi probe.
3. Policy stays `detect-learn` until the bake-in gate in OPENAPPSEC.md
   (≥1 full release cycle, every detect event triaged, rollback
   rehearsed) — promotion to `prevent-learn` and the `fail_open false`
   flip are separate, later, evidence-gated steps.
4. Note the residual: k8s WAF coverage (two-container IPC topology) is
   not part of the compose workflow — tracked as follow-up in
   OPENAPPSEC.md.

Unblocks: WAF live verification, and recurring CI regression coverage
for the Keycloak/Dapr live paths.

### F.1 eBPF program live load (Wave 31)

The first-party eBPF programs (`internal/ebpf` XDP service guard +
kprobe TCP-connect observer, `cmd/ebpfd`) compile and are spec-verified
in the sandbox but have never been loaded on a live kernel (no
capabilities/clang there — [EBPF-PROGRAMS.md](EBPF-PROGRAMS.md) has the
build matrix: bpf2go + clang in CI vs the pure-Go `asm` fallback).
Bring-up steps:

1. In CI (or any privileged Linux host ≥5.8): `go generate ./internal/ebpf/...`
   to build the CO-RE objects from `csrc/`, then run
   `go test ./internal/ebpf/ -run Live -v` (auto-skips without CAP_BPF).
2. Deploy `cmd/ebpfd` as a DaemonSet alongside Cilium; confirm
   `ebpfd_bpf_enabled 1` and rising `ebpfd_xdp_packets_total` on
   `/metrics`.
3. Apply `deploy/k8s/cilium/` per [CILIUM-EBPF.md](CILIUM-EBPF.md) —
   policies and Tetragon rules are statically validated
   (`scripts/validate-cilium.py`) but enforce only on a live cluster;
   watch `hubble observe --verdict DROPPED` during the default-deny
   bake-in exactly as the doc's rollout section prescribes.

---

## G. Postgres operations (read-replica routing + failover manager)

Base evidence: [PG-HA.md](PG-HA.md) — live drill showed streaming
replication at 0-byte lag and failover with RPO=0, but promotion was a
manual `pg_ctl promote` (RTO ≈ 12.7 s operator-bound) and no service
supported a read DSN at drill time. **Executor: platform ops** (DBA
role).

1. **Read-replica routing (`READ_DATABASE_URL`)** — **shipped in Wave
   28** (`appx.ReadDSN()`, live-proven two-DSN routing in
   `internal/store/read_replica_routing_test.go`; wired into
   analytics-svc and the audit read paths — verify/Export/reindex).
   Rollout: set `READ_DATABASE_URL` per service to the standby (or
   pgbouncer read pool), verify read traffic shifts
   (`pg_stat_activity` on the replica), keep `DATABASE_URL` as the
   single write target. Rollback: unset `READ_DATABASE_URL`.
2. **Failover-manager adoption (Patroni/repmgr)** — documented in
   [PG-HA.md](PG-HA.md) §8 (Wave 28) as the automated successor to the
   manual drill: detection, fencing, and promotion without an operator
   in the loop, driving RTO from operator-bound (~12.7 s manual) toward
   the manager's loop time. Adoption checklist: pick the manager,
   template its config against the tuned
   `deploy/tuning/postgresql.conf`, rehearse the same Drill B failure
   (kill primary → automatic promote → services reconnect), and document
   the new RTO in PG-HA.md's gap list.
3. **Old-primary rejoin** — `wal_log_hints = on` **shipped in Wave 28**
   in `deploy/tuning/postgresql.conf` (validated on PG 15.18), so
   `pg_rewind` can rejoin a promoted-then-replaced primary without a
   full `pg_basebackup` (PG-HA.md §5).
4. **Synchronous-standby decision** — async replication admits RPO > 0
   under lag; `synchronous_standby_names` is a latency-vs-durability
   product decision to take before go-live (PG-HA.md §8 item 2).
5. **Multi-AZ rerun** — repeat the replication/failover drills
   cross-host/cross-AZ; single-kernel drills proved the mechanics, not
   the failure domains.

Unblocks: read scale-out, automated RTO, and the last Postgres score
headroom in [PRODUCTION-READINESS.md](PRODUCTION-READINESS.md).

## H. Geospatial + lakehouse data operations (Wave 29 closures)

**Geospatial — code complete and live-verified; data/infra choices remain.**
Executor: platform ops + data.

1. **Boundary licence swap (required before commercial use)** — the
   Sedona analytics boundaries ship as GADM 4.1 level-1
   (`analytics/geo/ng_states.geo.json`), which is **non-commercial-only
   licensed**. Procure or derive a commercially-usable boundary set
   (GRID3 Nigeria, National Bureau of Statistics, or OSM-derived) and
   re-run `analytics/geo/fetch_gadm_ng_states.py`'s transform against it
   (the script's `NAME_1`→state_code map and loud-failure checks are the
   integration points). See [GEOSPATIAL.md](GEOSPATIAL.md) §6.
2. **Geocoding** — seam shipped (`internal/geo/geocode.go`, live-verified
   against public Nominatim). Production: self-host Nominatim (OSM) and
   set `GEOCODE_URL`; public-instance use must respect the OSM usage
   policy (1 req/s — the client self-throttles). Backfill:
   `scripts/geocode-backfill.sh`.
3. **Routing** — seam shipped (`internal/geo/routing.go`,
   OSRM/BRouter-compatible, live-verified against the public OSRM demo;
   responses carry `distance_source: "osrm"|"haversine"` provenance).
   Production: self-host OSRM or the team's OpenRide/BRouter engine and
   set `ROUTING_URL`; unset falls back to great-circle automatically.
4. **Tiles** — the staff map renders MapLibre + OSM raster with a WebGL
   → SVG-schematic fallback. For offline/sovereign operation, self-host
   tiles (Martin or pg_tileserv directly off `geo_point`) — roadmap.

**Lakehouse — pipelines verified; durable-object home remains.**

5. **Bronze mirror to object storage** — `analytics/lakes3.py` is
   code-complete (stdlib SigV4, FS fallback, `LAKE_S3_REQUIRED` fail
   closed). Set `LAKE_S3_BUCKET`, `LAKE_S3_ENDPOINT`,
   `LAKE_S3_ACCESS_KEY`, `LAKE_S3_SECRET_KEY` against the production
   bucket (the platform blobstore's S3/MinIO works).
6. **CDC connector choice** — the docker-less `pgcdc` path
   (test_decoding slot) is live-verified with transcripts
   ([CDC.md](CDC.md)); the Debezium connector remains the production
   option on a docker host (compose profile + `deploy/debezium/
   register.sh`). Either way: monitor slot retained-bytes — an inactive
   logical slot pins WAL forever.

Unblocks: commercially-clean geo analytics, production geocoding/
routing, durable lake storage, and near-real-time analytics freshness.

# TigerBeetle Ledger (Wave 16)

PFAEngine is adopting [TigerBeetle](https://tigerbeetle.com) as the ledger
**hot path**, keeping the Postgres journal (0013 WORM
`ledger_entry`/`ledger_posting`) as the **shadow/backup**. Adoption is gated
by **AC-05** (`internal/tbgate`, see [TRACEABILITY.md](TRACEABILITY.md)):
Postgres remains the default ledger until all six operational capabilities —
including `ledger-replay-parity` — pass with evidence.

```
                 Wave 16 Track A (this doc)            Wave 16 Track B
 ┌──────────────────────────────────────────┐   ┌───────────────────────────┐
 │ internal/tbledger                        │   │ internal/ledgerswitch     │
 │  Client (seam over tigerbeetle-go)       │──▶│  dual-write switch        │
 │  Engine (OpenAccount/Post/Balance/       │   │ internal/ledgerparity     │
 │          Entries/Journal/TBJournal)      │──▶│  AC-05 replay-parity job  │
 │ internal/store.TBAccountMapRepo (0036)   │   └───────────────────────────┘
 └──────────────────────────────────────────┘
```

## Architecture

- **Hot path**: `internal/tbledger.Engine` posts double-entry journal entries
  to the cluster as **one linked transfer chain per entry** — one TB transfer
  per posting pair, `flags.linked` on every event but the last, so the entry
  commits atomically or not at all.
- **Shadow/backup**: the dual-write switch (Track B) keeps the Postgres
  journal byte-for-byte in step; the parity job replays both and compares
  (`tbgate.LedgerParity`).
- **Money-path coverage (closed in Wave 19)**: the Wave-16 dual-mode
  bypass — recon (`recon.AttachLedger`) and ISPO (`ispo.SetLedger`)
  postings landing shadow-only because they held the concrete
  `*ledger.Ledger` — is closed: both engines now take the switchable
  `ledgerswitch.Backend` and cmd/member-svc wires them with
  `d.moneyLedger()`, so their postings route to the TigerBeetle primary
  (mirrored into the shadow) in `dual`/`tigerbeetle` mode and stay
  Postgres-only (zero behavior change) in `postgres` mode.
- **Amounts** stay integer minor units end to end (kobo/cents, DA-03) —
  TigerBeetle has no floats.

### Account mapping (`internal/tbledger/mapping.go`)

- **TB account id (u128)**: first 16 bytes of
  `sha256("pfaengine/tb-account/v1|" + tenant + "|" + account_id)`.
  Deterministic, collision-safe at our scale (~10^-27 birthday bound at 10^6
  accounts/tenant), with `tb_account_map (tenant_id, tb_id)` UNIQUE as the
  collision alarm. Forbidden values (0, 2^128-1) rehash with a deterministic
  retry suffix. The registry (migration `0036`) is the **reverse lookup**
  (tb_id → account_id) for the parity job and ops tooling.
- **TB ledger = currency**: `1=NGN`, `2=USD`. Note the deliberate inversion
  of the early brief sketch (which had ledger=account-type): TigerBeetle
  requires both legs of a transfer and the transfer itself to share one
  ledger, and double-entry postings almost always cross account types
  (Asset cash → Liability RSA). Currency is the only dimension postings
  never cross, so currency is the TB ledger. Cross-currency pairs are
  rejected engine-side with an FX-bridge error.
- **TB account code = type**: `1=ASSET, 2=LIABILITY, 3=EQUITY, 4=INCOME,
  5=EXPENSE, 6=SUSPENSE`. TB transfer code `1` = ordinary journal posting.

### Idempotency scheme

- `OpenAccount` is idempotent: the deterministic id makes re-opens answer
  `AccountExists`, which the engine treats as success (unlike the in-memory
  engine's `ErrAccountExist`).
- `Post` derives each transfer id as the first 16 bytes of
  `sha256("pfaengine/tb-transfer/v1|" + tenant + "|" + ref + "|" + debit +
  "|" + credit + "|" + seq)` (`seq` = posting-pair index). Re-posting the
  same reference reproduces identical ids; TigerBeetle answers
  `TransferExists` for every event and the engine returns
  `ErrDuplicateRef` with **zero double-apply**. Same reference with
  *different* postings is a hard error (id conflict), never silent.
- The entry reference is also stamped into `user_data_128`
  (`sha256(tenant|ref)`) and the pair index into `user_data_64` for
  cluster-side forensics.

## Environment

| Var             | Meaning                                              |
|-----------------|------------------------------------------------------|
| `TB_ADDRESSES`  | Comma-separated cluster addresses (`3001`, `host:3001,...`). Unset ⇒ **fail closed**: `NewFromEnv` returns `(nil, false, nil)` and the Postgres ledger stays the hot path. |
| `TB_CLUSTER_ID` | Cluster id as uint (default `0`, the single-node dev default). |

## Runbook: single-node dev cluster

Download the TigerBeetle release matching `tigerbeetle-go v0.17.0`
(see https://github.com/tigerbeetle/tigerbeetle/releases), then:

```sh
tigerbeetle format --cluster=0 --replica=0 --replica-count=1 ./tb-data
tigerbeetle start --addresses=3001 ./tb-data

# smoke test against the live cluster
TB_ADDRESSES=3001 TB_CLUSTER_ID=0 GOTOOLCHAIN=local \
  go test ./internal/tbledger/ -run TestSmokeRealCluster -v
```

Production requires a 3-node replicated cluster plus the AC-05 evidence
drills (`replication-3node`, `failover-drill`, `backup-restore-drill`,
`soak-test-72h`, `dual-control-export`, `ledger-replay-parity`) — see
`internal/tbgate` and TRACEABILITY.md.

## Toolchain requirement

`tigerbeetle-go` is pinned at **v0.17.0**: v0.18.x requires a Go 1.26
toolchain and this repo builds on Go 1.23. If the module graph ever
resolves `@latest`, build with `GOTOOLCHAIN=local` (and never bump the
`go` directive for this). The pin is documented in
`internal/tbledger/mapping.go`.

## Live cluster verification (Wave 26)

First-ever run of the TB path against a **real TigerBeetle cluster**
(the `TB_ADDRESSES`-gated smoke test had never executed against a live
cluster before this wave). Date: 2026-12-26 (UTC).

### Versions and topology

- TigerBeetle server **0.17.0** (`0.17.0+ac79031`, asset
  `tigerbeetle-x86_64-linux.zip` from the GitHub 0.17.0 release; the
  release notes pair it with `tigerbeetle-go@v0.17.0` — the pinned client
  in `go.mod`; no sha256 checksum is published on the release page, noted
  honestly). The release's `Oldest supported client version` is 0.16.4,
  so our client choice is wire-correct.
- Cluster: `replica_count=3` on localhost (`--addresses=3000,3001,3002`,
  data files `/tmp/tb3-{0,1,2}.tigerbeetle`, cluster id 0), plus a
  single-node cluster (`replica_count=1`, port 3000) for the smoke test.
- **Sandbox constraint (material)**: this box has 4 GiB RAM and no swap.
  Each 0.17.0 replica statically allocates ~1.3–1.4 GiB anonymous memory
  even with minimized caches (`--experimental --development
  --cache-grid=33MiB --cache-accounts=1MiB --cache-transfers=1MiB
  --cache-transfers-pending=1MiB --memory-lsm-manifest=8MiB`; the
  `--development` flag was needed to permit the small caches; the default
  `memory_size_max` is a 1 GiB compile-time pool and is not
  runtime-configurable). Three simultaneous replicas OOM (one was
  OOM-killed at boot, `CONSTRAINT_NONE`), so all drills ran with **at most
  2 of 3 replicas resident** — always quorum for `replica_count=3`, but
  warm-standby failover could not be measured. `--development` relaxes
  some safety checks; production drills must rerun on real hosts.

### Live-found bugs (fixed this wave)

1. **v0.17.0 result-code semantics** (`internal/tbledger/engine.go`,
   `client.go`): tigerbeetle-go v0.17.0 returns **one result row per
   event** with `AccountCreated`/`TransferCreated` for clean applies
   (the pre-0.17 contract returned rows only for failures). The engine
   treated `...Created` as a rejection, so **every** `OpenAccount`/`Post`
   failed against a real cluster (`smoke: create account cash:
   AccountCreated`). Fix: accept `AccountCreated`/`AccountExists` and
   `TransferCreated`/`TransferExists`; FakeClient now mirrors the
   one-row-per-event contract.
2. **`GetAccountTransfers` limit** (`engine.go` `Journal`): `Limit: 8192`
   exceeds the max transfers per reply message; the real client returns
   `ErrTooMuchData` (`too much data was sent or requested in this
   batch`). Fix: `Limit: 8189`.

Both bugs were invisible to the in-memory fake and only surfaced against
the live cluster — exactly what the gate is for.

### Drill transcripts (summaries)

**(a) Writes through tbledger (real client, 2-of-3 resident quorum).**
`zzdrill basic` (temporary harness, since removed): opened
cash/rsa/fee (first open 596 ms, idempotent re-opens ~0 ms), posted two
entries (`drill-a1`: cash dr ₦100 → rsa cr ₦95 + fee cr ₦5; `drill-a2`:
rsa dr ₦20 → cash cr ₦20), then read back cluster-native state:
`balance cash=8000 rsa=7500 fee=500` (kobo), journal line counts
3/2/1. **PASS.**

**(b) Leader failover.** Write loop (~5 writes/s, ₦1 cash→rsa each).
Primary identified as replica 0 by I/O deltas (`/proc/<pid>/io` —
`transition_to_normal ... primary` log lines are block-buffered and lag).
Killed primary (PID 8026) at 17:03:27.449Z after write #142; the
tigerbeetle-go client **blocked the in-flight write instead of
erroring** (no error surfaced at any point). Quorum reformed when
replica 1 (empty data file) was started at 17:03:55.570Z; replica 1
state-synced (logs show missed ops `op=49..145` replayed) and became
**primary at view=4 (17:04:02.668Z)**; write #143 completed at
17:04:05.546Z — **37.97 s total stall, of which ~28 s was the manual
restart delay and ~10 s replica cold-boot + state sync + view change**.
Zero failed writes, zero double-applies across 673 committed loop writes
(final balances cash=75300/rsa=74800/fee=500 kobo reconcile exactly with
the journal: 9500+500+673×100 dr vs 2000 cr on cash). Warm-standby
failover (expected sub-second view change) could not be measured — see
sandbox constraint. **PASS with caveat.**

**(c) Follower restart + catch-up.** Killed backup replica 2 at
17:05:13.878Z (write #484 stalled); restarted long-dead replica 0 at
17:05:18.880Z; replica 0 rejoined as **backup at view=4 within ~1.5 s**
of boot and write #484 committed after **6.302 s** (its stall window).
Replica 0 had missed ~340 writes + the failover; its log shows the
recovering→view_change→normal transition and state sync; subsequent
reads reconcile exactly. A *fresh* replica (empty file) joining quorum
and state-syncing was additionally proven by replica 1 in drill (b).
Continuous writes during a follower outage require 3 residents — not
possible here (sandbox constraint). **PASS with caveat.**

**(d) Backup/restore.** TB 0.17.0 exposes `format|start|recover|version|
repl` — **no logical export** (noted honestly).
1. *Quiesced file copy*: stopped replica 0, copied its data file
   (sha256 `26399f46…` both copies), deleted the original ("loss"),
   restored from the copy, restarted — replica rejoined and balances
   read back exact (75300/74800/500). **PASS.**
2. *Total loss via `tigerbeetle recover`*: destroyed replica 2's data
   file; `recover --cluster=0 --addresses=3000,3001,3002 --replica=2
   --replica-count=3` **blocks until a live quorum is reachable**
   (observed: it sat retrying connections until a second replica was
   started, then printed `2: success`); the recovered replica booted
   `recovering→view_change→normal backup (view=7)` and full state sync
   from peers restored every write — balances/journal line counts exact
   afterwards. **PASS.**
`scripts/backup-tb.sh` (quiesced `tb-snapshot` + canonical
`journal-export` replay from the Postgres WORM journal) matches what TB
actually offers; the journal dump remains the deterministic off-box
restore source.

**(e) Ledger replay parity (AC-05) against the live cluster + PG15.**
PG15.18 with migrations 0001–0041 applied (0010_postgis skipped), 85
tables. member-svc booted `LEDGER_BACKEND=dual` with
`TB_ADDRESSES=…3000,3001,3002` and a **dev-override evidence file**
(`/tmp/tb-gate-evidence-dev.json`, clearly labelled; the repo evidence
stays honest — see below): `ledger backend mode=dual primary_ok=true
shadow_lag=0`. Real API flow (`AUTH_DEV_MODE` staff headers): created
member `prs-1` (KYC in dev), opened its Fund VII FCY account
(DOMICILIARY source), posted contributions
`fcy:demo|prs-1|drill-tx-1` ($2,500.00) and `…drill-tx-2` ($1,000.00);
**replaying tx-2 returned the same reference with no double-post**
(total stayed 350000 cents). PG shadow `ledger_entry`/`ledger_posting`
hold rows `le-1`/`le-2` exactly; `tb_account_map` write-through rows
persisted for all accounts.
`POST /api/v1/jobs/tb-parity` (tenant `demo`):

```json
{"mode":"tigerbeetle","status":"match","accounts_compared":2,"matched":2,"divergences":[]}
```

Cross-checked cluster-natively via `tbledger.Journal`/`Balance`:
`fcy-custody-usd:demo` 350000 dr, `fcy-usd:prs-1` 350000 cr, 2 journal
lines each — line-for-line identical to the PG shadow. **PASS.**

**Fail-closed gate check (live):** rebooting member-svc with the honest
repo evidence file aborts boot as designed:
`AC-05 gate not passed — LEDGER_BACKEND=dual blocked, missing
capabilities: dual-control-export, soak-test-72h … failing closed`.
Dual mode is therefore **dev-verifiable end-to-end**, but remains gated
(and `LEDGER_BACKEND` default `postgres` is unchanged) until the two
outstanding capabilities pass for real.

### Gates after code changes

`gofmt -l` clean; `go vet` clean; `go build` clean;
`go test ./internal/tbledger ./internal/ledgerswitch
./internal/ledgerparity ./internal/tbgate` and
`go test ./cmd/member-svc -run "LedgerBackend|TBParity|Parity"` all
green; `TB_ADDRESSES`-gated `TestSmokeRealCluster` **passes against the
live single-node cluster** (first time ever).

### Honest remaining gaps

- **localhost ≠ multi-AZ**: all replicas share one kernel/disk; no
  network partition, clock-skew, or correlated-failure realism.
- **No 72 h soak** (`soak-test-72h` stays false in the gate evidence).
- **No production data**; drill volumes are small (hundreds of writes).
- Only 2-of-3 replicas resident during drills (4 GiB sandbox RAM);
  warm-standby failover latency unmeasured; `--development` flag used to
  shrink caches (relaxes some safety checks).
- `dual-control-export` stays false (not addressed this wave).
- The parity job compares the live dual-write window (the TB feed is the
  engine journal of posts made in this process lifetime); boot-time
  cluster-replay restore remains future work, as documented in
  `engine.go`.

## Wave 27: shortened soak + dual-control export (2026-12-26)

Wave 27 closed `dual-control-export` for real and ran an honest
**shortened** soak (a literal 72 h soak is impossible in-session; the
capability deliberately stays failed — see below).

### Wave 27 shortened soak

Harness: **`cmd/tbsoak`** (permanent ops tool; the same binary runs the
real 72 h soak with `TB_SOAK_MINUTES=4320` on production hosts). Live
run 2026-12-26 18:14–18:34Z (UTC), tenant `soak-1798308845`:

- **Topology**: 2-replica `replica_count=2` cluster (ports 3000/3001,
  data files `/tmp/tbsoak-r{0,1}.tigerbeetle`, minimized caches per the
  Wave 26 sandbox-constraint notes). 2 replicas fit in the 4 GiB RAM
  budget (each replica RSS ~1.38 GiB); a 3rd replica does NOT fit.
- **Load**: sustained mixed write load for **20m08s wall-clock** — 512
  pre-opened accounts (ASSET/LIABILITY/INCOME/EXPENSE, NGN) plus a
  trickle of fresh mid-soak account opens (**572 total opens**), and
  **132,427 journal entries / 172,119 transfers** (~110 entries/s
  sustainable sandbox rate, throttled via `TB_SOAK_RATE=125`; the
  unthrottled calibration burst measured ~3,070 entries/s against the
  same cluster — the >900K-tps-class cluster headroom is real hardware
  territory, documented honestly). Entry shapes mix plain contributions,
  withdrawals, fee splits and multi-pair entries (2–3 linked transfers
  per chain).
- **Parity DURING the soak**: 40 parity ticks (every 30 s) running the
  jobs-endpoint pattern — `ledgerparity.Compare` (`tbgate.LedgerParity`
  per account over both journals) PLUS cluster-native read-backs
  (`Engine.Balance` over `LookupAccounts` for a sample, and
  `Engine.Journal` over `GetAccountTransfers` for a rotating account,
  counting expected transfer legs with the engine's debit→credit
  pairwise matching). **All 40 ticks `status=match`.**
- **Mid-soak replica restart**: backup replica 0 (PID 5597) killed at
  ~10 min (18:24:14Z); with `replica_count=2` the remaining primary lost
  quorum and the tigerbeetle-go client **blocked writes in flight —
  zero errors, zero double-applies** (harness logged one stall:
  `write soak-6-6230 took 1m10.055s`, the manual-restart window).
  Replica 0 was restarted at 18:25:12Z, state-synced (checkpoint logs at
  op=278432) and rejoined; writes resumed immediately.
- **Result**: `PASS — 132427 entries, 172119 transfers, 572 accounts,
  0 errors, parity match over 20m8s`; final full-account cluster-native
  balance sweep (cluster == shadow for every account). Report:
  `write_errors=0, parity_runs=40, parity_failures=0, stalls_over_5s=1`.
- **Honesty**: `soak-test-72h` in `deploy/tb-gate-evidence.json` stays
  **`passed: false`** — its evidence text now records this shortened
  soak (N writes, 0 errors, parity match) with the full 72 h run
  explicitly outstanding. The AC-05 gate continues to fail closed on it.

### Wave 27 dual-control export (live run)

Feature (real, not procedural): **internal/tbexport** (dual-control
request state machine, durable via the shared snapshot framework like
every pending-state engine) + member-svc routes
(`cmd/member-svc/jobs_tbexport.go`, OpenAPI Wave 27 block):

- `POST /api/v1/jobs/tb-evidence-export/request` (staff; audited
  `tb_evidence_export.request`) → PENDING request.
- `POST /api/v1/jobs/tb-evidence-export/{id}/approve` (staff;
  **approver ≠ requester → else 422 `DUAL_CONTROL_VIOLATION`**,
  audited `tb_evidence_export.approve_denied`) → produces the bundle:
  `tb-gate-evidence.json` (gate evidence copy), `parity-report.json`
  (live `tbgate.LedgerParity` run — divergence recorded honestly),
  `journal-export.jsonl.gz` (journal replay payload per
  `scripts/backup-tb.sh`), `manifest.json` (per-file sha256; the
  manifest digest is pinned on the request + audit
  `tb_evidence_export.approve`). One export per request (re-approval
  409); a build failure is 500 and leaves the request PENDING.
- `GET /api/v1/jobs/tb-evidence-export/{id}` → status.

Live transcript (2026-12-26 18:37Z, member-svc `LEDGER_BACKEND=dual`
against the running 2-replica cluster + PG15, dev-override evidence
file per the Wave 26 convention — repo evidence stays authoritative):

1. Real money-path writes for a non-vacuous parity artifact: member
   `prs-2` created (KYC dev), Fund VII FCY (USD, DOMICILIARY) account
   opened, contributions `fcy:demo|prs-2|w27-live-1` ($2,500.00) and
   `…w27-live-2` ($1,000.00) posted through the dual backend;
   `POST /api/v1/jobs/tb-parity` → `status=match,
   accounts_compared=2, matched=2, divergences=[]`.
2. Request (staff `alice`) → `201` PENDING `tbx-000001`.
3. **Live tamper check**: `alice` self-approves → **422
   `DUAL_CONTROL_VIOLATION`**, state unchanged.
4. Distinct staff `bob` approves → `200` EXPORTED; bundle
   `/tmp/tb-exports/demo/tbx-000001` — every artifact's sha256
   re-verified against disk (`sha256sum` matches `files[]`), manifest
   digest `d1f5577c…1873ee`; `parity-report.json`
   `{"mode":"tigerbeetle","status":"match","accounts_compared":2,
   "matched":2}`; `journal-export.jsonl.gz` holds the 4 posting lines of
   the two live contributions (350000 cents both sides).
5. GET → EXPORTED; third actor re-approval → 409. WORM audit rows:
   `alice tb_evidence_export.request`, `alice
   tb_evidence_export.approve_denied`, `bob tb_evidence_export.approve`.
6. Durability: `tbexport.request` snapshot row in `state_snapshot`;
   after a member-svc restart the request reads back EXPORTED with both
   actors and the manifest digest, and new IDs continue (`tbx-000002`).

`dual-control-export` in `deploy/tb-gate-evidence.json` is now
**`passed: true`** with this transcript. The gate still fails closed on
`soak-test-72h` alone.

### Wave 27 honest remaining gaps

- The soak was 20 minutes, not 72 hours, at ~110 entries/s against
  2 localhost replicas — production rerun on real hosts outstanding.
- Export bundles land on local disk (`TB_EXPORT_DIR`); object-storage
  upload (storage-svc) is not wired (scripts/backup-tb.sh already has
  that convention for the same artifacts).
- The exported `journal-export.jsonl.gz` uses the durable PG journal
  feed (line per posting with reference), matching the parity job's
  replay unit; byte-parity with `scripts/backup-tb.sh`'s psql dump is
  trivially derivable (same tables, same order).

## Wave 28: extended soak + export bundles → object storage (2026-12-26)

### Wave 28 extended soak

Live run 2026-12-26 **21:38–22:38Z** (UTC), tenant
`soak-w28r-1798321126`, same `cmd/tbsoak` harness against a real
**2-replica `replica_count=2`** TigerBeetle 0.17.0 cluster (ports
3000/3001, minimized caches per the Wave 26 sandbox-constraint notes):

- **Duration**: **1h0m2s wall-clock** (`TB_SOAK_MINUTES=60`; the brief's
  documented minimum for unstable environments — see the honesty note
  below on the destroyed 90-minute attempt).
- **Load**: 256 pre-opened accounts (ASSET/LIABILITY/INCOME/EXPENSE,
  NGN) + mid-soak trickle opens (**328 total opens**), sustained mixed
  entries (plain contributions, withdrawals, fee splits, multi-pair
  linked chains) paced at `TB_SOAK_RATE=50` — **167,123 journal
  entries / 217,379 transfers** (~46 entries/s), `TB_SOAK_MAX_ENTRIES`
  and the journal memory budget kept deliberately smaller than Wave 27
  after the host-instability lesson below.
- **Parity DURING the soak**: **115 parity ticks** (every 30 s;
  `ledgerparity.Compare` = `tbgate.LedgerParity` per account over both
  journals, PLUS cluster-native `Balance` samples and rotating
  full-history `Journal` cross-checks). **All 115 `status=match`**, 0
  parity failures.
- **Mid-soak replica event**: backup replica 0 killed at ~21:44Z
  (deliberate, to free sandbox RAM for the Wave 28 build/test gates);
  with `replica_count=2` the surviving primary lost quorum and the
  tigerbeetle-go client **blocked writes in flight — zero errors, zero
  double-applies** (harness logged one stall: `write soak-6-1375 took
  3m50.187s`). Replica 0 was restarted at 21:48Z, state-synced from the
  primary and rejoined; writes resumed immediately and all subsequent
  parity ticks matched.
- **Result**: `PASS — 167123 entries, 217379 transfers, 328 accounts,
  0 errors, parity match over 1h0m2s`; report `write_errors=0,
  parity_runs=115, parity_failures=0, stalls_over_5s=1`,
  `final_parity_status=match`, `cluster_native_check=match` (final
  full-account cluster-native balance sweep: cluster == shadow for
  every account).
- **Honesty note**: a first Wave 28 attempt at `TB_SOAK_MINUTES=90`
  ran cleanly to **~250K entries over ~85 minutes** (parity tick #143,
  0 write errors, 0 parity failures, one earlier mid-soak replica
  restart absorbed with a 3m55s client stall) before an unrelated
  process storm OOM-killed the backup replica and the sandbox host
  **rebooted**, destroying the run and its logs. The completed
  60-minute rerun above is the evidence of record.
- **`soak-test-72h` in `deploy/tb-gate-evidence.json` stays
  `passed: false`** — its evidence text now records this run; the full
  72 h soak remains outstanding and the AC-05 gate still fails closed
  on it alone (verified live: `tbgate.Assess` over the repo evidence
  reports `missing=[soak-test-72h]`). The documented path is unchanged:
  `TB_SOAK_MINUTES=4320 go run ./cmd/tbsoak` on production hosts.

### Wave 28 export bundles → object storage

The Wave 27 residual — export bundles landing on local disk only
(`TB_EXPORT_DIR`) — is closed. On approval the dual-control export
route (`cmd/member-svc/jobs_tbexport.go`) now, after building the
bundle locally, **uploads every artifact to the wired object store**
(`internal/blobstore`: OpenDAL storage-svc / S3 SigV4 / FS fallback)
under the canonical key prefix **`tb-exports/{tenant}/{requestID}/`**:

- The **blob key of each artifact is recorded in `manifest.json`
  BEFORE the manifest is hashed** (`tbexport.FileEntry.BlobKey`, plus
  `Bundle.BlobPrefix` on the committed request), so the pinned manifest
  digest — the value sealed on the request and in the WORM audit
  record — covers both the artifact bytes and their durable
  object-storage locations.
- The local `TB_EXPORT_DIR` copy stays as a **cache**; the object store
  is the durable copy.
- **Fail-closed on store outage**: a blob-upload failure fails the
  approve with `500 EXPORT_BUILD_FAILED` and leaves the request
  PENDING (retryable) — an export is never half-produced. This mirrors
  the blobstore convention: member-svc boot is already fail-closed on
  partial S3 config or `BLOB_REQUIRED=true`, and dev falls back to the
  filesystem store (so uploads still happen against `BLOB_FS_ROOT` in
  dev). A nil store remains a test-only seam producing the pre-Wave-28
  local-only bundle with empty blob keys.
- Coverage: `cmd/member-svc/jobs_tbexport_test.go` Wave 28 block —
  upload-called-on-approve against an FS blobstore (blob keys in the
  manifest, object bytes re-hashed equal to the manifest sha256s),
  fail-closed outage + retry-after-recovery, and the no-store
  fallback. The pre-existing dual-control flow test stays green.

### Wave 28 honest remaining gaps

- The soak was 60 minutes (a destroyed 90-minute attempt aside), not
  72 hours, at ~46 entries/s against 2 localhost replicas — the
  production rerun on real hosts remains the only outstanding AC-05
  item.
- The sandbox host proved unstable under multi-hour memory pressure
  (4 GiB RAM, 2 replicas statically ~1.38 GiB RSS each, external
  processes competing); evidence generated here must be regenerated on
  production hardware before adoption.
- Blob-upload evidence is test-level (FS blobstore); a live
  storage-svc/MinIO end-to-end export is future work.

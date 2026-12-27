# TEMPORAL-LIVE — first live end-to-end verification of the Temporal integration

Date: 2026-12-26 (sandbox). Track: verification (no code changes were required — see
"Live-found bugs": none).

## Verdict

The Temporal integration — `internal/workflow` (starter/worker/activities),
`cmd/worker`, `cmd/wf-smoke` — was exercised for the **first time against a live
Temporal server** and passed end-to-end on the first run, with every activity
completing on **Attempt 1** (zero retries, zero workflow-task failures).

Two workflows were proven live:

| Workflow | Workflow ID | Result |
|---|---|---|
| `TransferWorkflow` | `live-transfer-1` | **COMPLETED**, result `"NOTIFIED"` |
| `LivenessCampaignWorkflow` (batch mode) | `liveness-campaign-live-1` | **COMPLETED**, result `null` |

## Versions

- Temporal CLI **1.11.0** (dev server: Temporal Server **1.33.0**, UI 2.61.0),
  static binary from github.com/temporalio/cli releases
  (`temporal_cli_1.11.0_linux_amd64.tar.gz`, github.com reachable directly — no
  mirror needed).
- Server started with: `temporal server start-dev --ip 127.0.0.1 --port 7233
  --ui-port 8233`. Persistence: embedded sqlite, **in-memory** (per the start-dev
  banner; `temporal operator cluster describe` reports `sqlite`/`sqlite`).
- Go **1.23.4** (`GOTOOLCHAIN=local`), `go.temporal.io/sdk v1.29.1` per go.mod.
- PostgreSQL **15** on `:55432` (socket `/tmp/pgsock`), fresh cluster, migrations
  `db/migrations/0001`–`0041` applied with `ON_ERROR_STOP=1` — all clean
  (`0010_postgis` skipped as instructed; first run so no `0011_cdc`
  publication-already-exists collision).

## Topology under test

| Process | Port | Env of note |
|---|---|---|
| `temporal server start-dev` | 7233 (gRPC), 8233 (UI) | in-memory sqlite |
| `cmd/worker` (`/tmp/pfa-worker`) | — | `TEMPORAL_HOST_PORT=127.0.0.1:7233`, `TRANSFER_SERVICE_URL=http://localhost:8093`, `NOTIFICATION_SERVICE_URL=http://localhost:8089`, `DATABASE_URL=postgres://postgres@localhost:55432/postgres?sslmode=disable`, `AUTH_DEV_MODE=true` |
| `cmd/transfer` | 8093 | `DATABASE_URL=…`, `AUTH_DEV_MODE=true`, `TEMPORAL_HOST_PORT` unset (direct path only — wf-smoke starts the workflow itself) |
| `cmd/notification` | 8089 | `DATABASE_URL=…`, `AUTH_DEV_MODE=true` |
| `cmd/member-svc` | 8096 | `DATABASE_URL=…`, `AUTH_DEV_MODE=true` (for the liveness path) |
| `cmd/wf-smoke` | — | `TEMPORAL_HOST_PORT=127.0.0.1:7233`, `TRANSFER_SERVICE_URL=http://localhost:8093` |

Worker boot log: `[worker] db: connected` → `[activity] service-token issuer
configured (subject=svc-temporal-worker)` → `Started Worker Namespace default
TaskQueue pfaengine-core`. The dev HMAC service token
(`dev-signing-secret-0123456789` shared default under `AUTH_DEV_MODE=true`)
was accepted by member-svc's `requireStaff` gate on the executor callback —
the service-token path is live-verified, not just the happy HTTP path.

## TransferWorkflow evidence (workflow ID `live-transfer-1`)

wf-smoke transcript (`tee /tmp/wf-smoke-transcript.txt`):

```
created transfer: trf-1
started: live-transfer-1
state after start: AWAITING_SETTLEMENT
LIVE RESULT: NOTIFIED
```

Event history (`temporal workflow show --workflow-id live-transfer-1`, 40 events)
— exact activity chain:

```
 1  WorkflowExecutionStarted            (TransferWorkflow)
 5  ActivityTaskScheduled               ValidateTransfer      → Completed
11  ActivityTaskScheduled               AwaitRTSWindow        → Completed
17  ActivityTaskScheduled               SubmitToRTS           → Completed
23  TimerStarted                        (30-day RTS SLA timer)
24  WorkflowExecutionSignaled           rts-settlement
28  ActivityTaskScheduled               SettleTransferValue   → Completed
34  ActivityTaskScheduled               NotifyMember          → Completed
40  WorkflowExecutionCompleted          Result "NOTIFIED"
```

`temporal workflow list`:

```
   Status      WorkflowId           Type
 Completed  live-transfer-1   TransferWorkflow
```

Worker activity log — every activity on **Attempt 1** (no retries needed):

```
DEBUG ExecuteActivity … WorkflowID live-transfer-1 Attempt 1 ActivityType ValidateTransfer
DEBUG ExecuteActivity … WorkflowID live-transfer-1 Attempt 1 ActivityType AwaitRTSWindow
DEBUG ExecuteActivity … WorkflowID live-transfer-1 Attempt 1 ActivityType SubmitToRTS
DEBUG ExecuteActivity … WorkflowID live-transfer-1 Attempt 1 ActivityType SettleTransferValue
DEBUG ExecuteActivity … WorkflowID live-transfer-1 Attempt 1 ActivityType NotifyMember
```

Service-side effect (the HTTP activities mutated real state):
`GET /v1/transfers/trf-1` →

```json
{"id":"trf-1","tenant_id":"t1","direction":"OUT","state":"NOTIFIED",
 "quarter":"2027-Q1","etd":"2027-03-31T00:00:00Z",
 "initiated_at":"2026-12-26T12:30:34.758Z","settled_at":"2026-12-26T12:30:37.789Z"}
```

i.e. `SubmitToRTS` moved the transfer into the 2027-Q1 cycle and
`SettleTransferValue` settled it; the workflow state query (`state after start:
AWAITING_SETTLEMENT`) matched the durable selector point.

## LivenessCampaignWorkflow evidence (workflow ID `liveness-campaign-live-1`)

Batch mode (`LivenessInput{TenantID:"t1", RSAID:""}`), started via
`temporal workflow start --type LivenessCampaignWorkflow --task-queue
pfaengine-core --input '{"TenantID":"t1","RSAID":""}'`:

- History: `ActivityTaskScheduled RunRetireeCampaign → Completed →
  WorkflowExecutionCompleted` (Attempt 1).
- Worker log: `[activity] campaign.run tenant=t1 done` — meaning the activity
  received a 2xx from member-svc `POST /api/v1/jobs/retiree-campaign` with the
  `X-Workflow-Executor: direct` marker (executor-callback path, no recursion)
  and a valid HMAC service token (passed `requireStaff`).
- Campaign ran against the fresh DB: 0 due-soon / 0 suspended (expected — no
  retirees seeded).

## Live-found bugs

**None.** No code changes were made. The entire flow (worker registration via
`RegisterAll`, string-name activity registry, retry classification, idempotent
read-back logic, service-token issuer, wf-smoke orchestration) worked against
the live server on the first attempt.

Minor operational notes (not bugs):
- `cmd/notification` logs `i18n bundles unavailable` when started outside the
  repo root; replies fall back to message keys. Cosmetic in this sandbox.
- `start-dev` persistence is **in-memory** (embedded sqlite); nothing survives
  a server restart.

## Reproduce

```sh
# toolchain
tar xzf /mnt/agents/toolchains/go1.23.4.linux-amd64.tar.gz -C /tmp
export PATH=/tmp/go/bin:$PATH GOTOOLCHAIN=local GOFLAGS=-mod=mod \
  GOPROXY=https://goproxy.cn,https://goproxy.io,direct GOSUMDB=off \
  GOCACHE=/tmp/gocache2 GOPATH=/tmp/gopath CGO_ENABLED=1

# temporal dev server
curl -sL -o /tmp/temporal-cli/cli.tar.gz \
  https://github.com/temporalio/cli/releases/download/v1.11.0/temporal_cli_1.11.0_linux_amd64.tar.gz
mkdir -p /tmp/temporal-cli && tar xzf /tmp/temporal-cli/cli.tar.gz -C /tmp/temporal-cli
nohup /tmp/temporal-cli/temporal server start-dev --ip 127.0.0.1 --port 7233 --ui-port 8233 &

# postgres 15 + migrations 0001..0041 (skip 0010_postgis)
tar xzf /mnt/agents/toolchains/pg15-full.tar.gz -C /tmp
export LD_LIBRARY_PATH=/tmp/pgsys/usr/lib/x86_64-linux-gnu
PGBIN=/tmp/pgsys/usr/lib/postgresql/15/bin
$PGBIN/initdb -A trust -U postgres -D /tmp/pgdata15
nohup $PGBIN/postgres -p 55432 -k /tmp/pgsock -D /tmp/pgdata15 &
for f in db/migrations/0*.sql; do [ "${f##*/}" = 0010_postgis.sql ] && continue
  $PGBIN/psql -h /tmp/pgsock -p 55432 -U postgres -d postgres -v ON_ERROR_STOP=1 -q -f "$f"; done

# build + run
go build -o /tmp/pfa-worker ./cmd/worker
go build -o /tmp/transfer-svc ./cmd/transfer
go build -o /tmp/notify-svc ./cmd/notification
go build -o /tmp/member-svc ./cmd/member-svc
go build -o /tmp/wf-smoke ./cmd/wf-smoke
export AUTH_DEV_MODE=true DATABASE_URL=postgres://postgres@localhost:55432/postgres?sslmode=disable
PORT=8093 nohup /tmp/transfer-svc &          # TEMPORAL_HOST_PORT unset (direct path)
PORT=8089 nohup /tmp/notify-svc &
PORT=8096 nohup /tmp/member-svc &
TEMPORAL_HOST_PORT=127.0.0.1:7233 TRANSFER_SERVICE_URL=http://localhost:8093 \
  NOTIFICATION_SERVICE_URL=http://localhost:8089 nohup /tmp/pfa-worker &

# smoke + verify
TEMPORAL_HOST_PORT=127.0.0.1:7233 TRANSFER_SERVICE_URL=http://localhost:8093 /tmp/wf-smoke
/tmp/temporal-cli/temporal workflow show --address 127.0.0.1:7233 --workflow-id live-transfer-1
/tmp/temporal-cli/temporal workflow start --address 127.0.0.1:7233 \
  --task-queue pfaengine-core --type LivenessCampaignWorkflow \
  --workflow-id liveness-campaign-live-1 --input '{"TenantID":"t1","RSAID":""}'
```

## Honest remaining gaps

- **Dev server only**: single-node `start-dev` with in-memory sqlite — no
  3-node cluster, no real persistence (Cassandra/Postgres visibility), no
  failover, no mTLS, no non-default namespace, and dynamicconfig tuning is not
  live-verified.
- `ClaimWorkflow`, `DeathClaimWorkflow`, `FCYReturnWorkflow` and the
  per-retiree (12-month timer) liveness mode were **not** driven live (batch
  liveness and transfer paths were). The per-retiree mode needs timer
  manipulation or a long wait.
- SLA-breach path (`RaiseSLAAlarm` on the 30-day timer) not exercised live —
  would need the settlement signal withheld + server time skip.
- Retry/idempotency read-back logic (4xx duplicate reconciliation) was not
  triggered because every activity succeeded on Attempt 1; it remains covered
  only by unit tests.
- Services' durable DB usage was incidental (readyz probes, repos); the
  transfer state machine itself is in-memory in `cmd/transfer`, so this run
  proves the Temporal/HTTP wiring, not transfer persistence.
- `cmd/scheduler`-driven enqueue of the liveness campaign (cron → member-svc →
  `StartLivenessCampaign`) was bypassed — the workflow was started directly via
  the CLI.

## Failure modes (live) — second pass, 2026-12-26 (same sandbox)

Wave 22 proved the happy path; this pass proved the **failure semantics**
live against a fresh dev server (in-memory sqlite — the earlier server was
gone after the /tmp wipe) and a fresh PG15 cluster (migrations `0001`–`0041`,
no `0042` present; `0010_postgis` skipped). Same builds/env as above.
**No code changes were required — no live-found bugs.**

### (a) transfer-svc down at workflow start → activity retry backoff → recovery

Workflow `failmode-transfer-a` (`TransferWorkflow`, `TransferID: trf-1`)
started while transfer-svc was **down** (`:8093` connection refused). Worker
log — the retry policy (`MaximumAttempts: 5`, default backoff: initial 1s,
coefficient 2.0) in action:

```
21:22:49 Attempt 1 ValidateTransfer ERROR ... connection refused (retryable)
21:22:50 Attempt 2 ValidateTransfer ERROR ... connection refused (retryable)   (+1s)
21:22:52 Attempt 3 ValidateTransfer ERROR ... connection refused (retryable)   (+2s)
21:22:56 Attempt 4 ValidateTransfer ERROR ... connection refused (retryable)   (+4s)
21:23:04 Attempt 5 ValidateTransfer ERROR ... connection refused (retryable)   (+8s)
→ workflow FAILED (attempts exhausted, ~15s window after ~15s of backoff)
```

`temporal workflow describe` mid-retry showed the pending activity with the
live attempt counter, next `ScheduledTime` and classified `LastFailure`:

```
ActivityId 5  Type ValidateTransfer  State Scheduled
Attempt 5     MaximumAttempts 5      ScheduledTime 7 seconds from now
LastFailure  "GET http://localhost:8093/v1/transfers/trf-1: ... connection refused (retryable)"
```

Rerun as `failmode-transfer-b` with transfer-svc restarted **inside the
backoff window** (service up + `trf-1` recreated at t≈+5.5s): attempts 1–3
failed (t+0/+1/+3s), **attempt 4 at t+7s succeeded**, then
`AwaitRTSWindow`/`SubmitToRTS` completed on Attempt 1 → `AWAITING_SETTLEMENT`
→ (after signal + worker restart, below) **COMPLETED, result "NOTIFIED"**.
Event history shows the 7-second gap between schedule and start of the first
activity — the retried attempts are otherwise invisible in history (they live
in the pending-activity mutable state, as shown by `describe`):

```
 5  13:23:51Z  ActivityTaskScheduled  ValidateTransfer
 6  13:23:58Z  ActivityTaskStarted    ← 7s = 3 failed attempts + backoff
 7  13:23:58Z  ActivityTaskCompleted
```

Honest caveat: transfer-svc keeps transfers **in-memory** (restart loses
state), so the recovery included re-creating `trf-1` via `POST /v1/transfers`
after the service restarted. The Temporal semantics (retry → resume →
complete) are proven; the service's own statelessness is a known
documented gap (see Wave-22 notes).

Bonus classification evidence: workflow `transfer:trf-dedupe` referenced a
nonexistent transfer → `GET ... -> 404` surfaced as
`(type: HTTP_404, retryable: false)` and the workflow failed on **Attempt 1**
— the 4xx-non-retryable / network-error-retryable classification
(`internal/workflow/activities.go: httpError`) works live.

### (b) Duplicate workflow start → deduped, treated as success

Deterministic workflow IDs (`transfer:{id}`) make a retried enqueue a no-op.
Live proof at three layers:

1. **App enqueue path live**: transfer-svc started with
   `TEMPORAL_HOST_PORT=127.0.0.1:7233`; `POST /v1/transfers` logged
   `transfer: TransferWorkflow started id=transfer:trf-1 for transfer trf-1`
   and the workflow appeared running.
2. **Duplicate start against the live server** (CLI and raw SDK): both
   returned the **existing run** (same RunId `01a2b287-…`, history still has
   exactly ONE `WorkflowExecutionStarted`) with no error. Mechanism: the Go
   SDK (v1.29.1, `internal_workflow_client.go:1637`) swallows
   `WorkflowExecutionAlreadyStarted` by default
   (`WorkflowExecutionErrorWhenAlreadyStarted=false`) and returns the
   existing run.
3. **Starter mapping**: `internal/workflow/starter.go: start()` maps
   `WorkflowExecutionAlreadyStarted` to `nil` explicitly (belt-and-braces
   for the reuse-policy/conflict-policy paths where the error does surface);
   unit test `TestStartDedupesAlreadyStarted` — PASS.

Net: duplicate orchestration cannot happen; exactly-once for side effects
remains activity-level idempotency (as designed, see starter.go header).

### (c) Query mid-flight (state visibility)

While `failmode-transfer-b` was parked on the 30-day settlement selector:

```
$ temporal workflow query --workflow-id failmode-transfer-b --type state
QueryResult  "AWAITING_SETTLEMENT"
```

matches the workflow's `SetQueryHandler(QueryState)` selector point. With
the worker killed (below), the same query **times out** (`query timed out
before a worker could process it`) — live proof the query handler executes
on the worker, and that the workflow itself is paused-but-intact, not lost.

### (d) Worker kill + restart mid-workflow → durable resume

Worker (PID 5879) killed while `failmode-transfer-b` awaited settlement;
signal sent into the void; worker restarted ~44s later. Event history:

```
23  13:23:58Z  TimerStarted               (30-day SLA timer)
24  13:24:23Z  WorkflowExecutionSignaled  rts-settlement   ← durably recorded server-side
25  13:24:23Z  WorkflowTaskScheduled
26  13:24:28Z  WorkflowTaskTimedOut       ← worker dead; task returned to the queue
27  13:24:28Z  WorkflowTaskScheduled      ← waits ~39s, nothing lost
28  13:25:07Z  WorkflowTaskStarted        ← restarted worker (PID 6715) picks it up
30  ActivityTaskScheduled  SettleTransferValue → Completed
36  ActivityTaskScheduled  NotifyMember       → Completed
42  13:25:07Z  WorkflowExecutionCompleted  Result "NOTIFIED"
```

Service-side effect confirmed post-resume: `GET /v1/transfers/trf-1` →
`"state":"NOTIFIED"`, `settled_at` set. The signal sent while no worker was
polling was **not** lost — it was recorded in history (event 24) and
processed on resume.

### Verdict (failure modes)

| Experiment | Result |
|---|---|
| (a) activity down at start | Retry w/ exponential backoff (1s→8s observed), attempts visible in `describe`; recovery to COMPLETED when service returns inside the retry window; FAILED cleanly (no stuck workflow) when it doesn't |
| (b) duplicate start | Deduped to the existing run at SDK+starter layers; single `WorkflowExecutionStarted` in history |
| (c) mid-flight query | Returns live workflow state; times out (correctly) when the worker is down |
| (d) worker kill/restart | `WorkflowTaskTimedOut` → task re-queued → resumed and COMPLETED; signal not lost |

All four behaviors match the code's documented semantics; **no code
changes**. All processes started for this pass were killed by PID at the end.

---

## Remaining workflows (live) — third pass, 2026-12-26 (same sandbox, fresh env)

This pass extended the live verification to **every remaining registered
workflow** (`ClaimWorkflow`, `DeathClaimWorkflow`, `FCYReturnWorkflow`, and
the per-retiree mode of `LivenessCampaignWorkflow`) plus the **SLA-breach
branch of every workflow** (`TransferWorkflow` included). Environment was
rebuilt from scratch after a `/tmp` wipe: Go 1.23.4, fresh PG15 cluster
(`:55432`, migrations `0001`–`0041`, `0010_postgis` skipped, no `0042`
present), Temporal CLI 1.11.0 dev server (in-memory sqlite) on
`127.0.0.1:7233`. Services: `cmd/worker`, `cmd/benefit` (:8092),
`cmd/member-svc` (:8096), `cmd/notification` (:8089), `cmd/transfer`
(:8093) — all with `DATABASE_URL` + `AUTH_DEV_MODE=true`; benefit-svc also
with `PENCAS_URL=http://127.0.0.1:8099` / `PENCAS_KEY` / `PENCAS_PFA_CODE`
pointed at a **local PenCas stub** (python http.server returning a
spec-shaped `ACCEPTED` receipt echoing the envelope SHA-256 — the
fail-closed receipt validation in `internal/pencomrails` passed against
it). RSA balances were seeded straight into `ledger_entry`/`ledger_posting`
(+ `ledger_account`, mirroring member-svc's `OpenAccount` write-through).

### LIVE-FOUND BUG (fixed): benefit payout path dead on any fresh process

The very first `ClaimWorkflow` run (`claim-live-1`) **FAILED** with
`PAYMENT_FAILED_COMPENSATED` — `InstructCustodianPayment` returned
`HTTP_422` (non-retryable, Attempt 1, correct classification):

```
POST http://localhost:8092/v1/claims/clm-1/instruct-payment -> 422:
{"error":"benefit: member RSA balance insufficient for payout: have 0.00,
need 50000.00","code":"INSUFFICIENT_BALANCE"}
```

despite `member-rsa:rsa-live-1` carrying a funded balance in the durable
journal (`benefit: ledger restore: merged 2 durable entries` in the same
request). Root cause: `AttachAccountRecorder` (Wave 5, 0017) writes every
`OpenAccount` through to `ledger_account`, but **no service ever reads the
registry back** — `LedgerAccountRepo.Accounts()` had zero callers outside
`cmd/ledger`'s read API. The journal is shared; the chart of accounts was
process-local. On any fresh benefit process `Balance(member-rsa:…)`
returned 0 (account unknown to the in-memory engine) →
`INSUFFICIENT_BALANCE`; had the check passed, `Post` would have failed
`ErrNoAccount`. Every payout (`InstructPayment`, and the death-claim
clearing path built on it) was fail-closed dead code until the process
happened to open the account itself. Unit tests never caught it because
they pre-open accounts in-process.

**Fix (minimal, reported prominently per the track rules):**
`cmd/benefit/main.go` now rehydrates the durable account registry into the
engine at boot, per tenant, right after the claim snapshot restore and
before the server accepts traffic (`acctRepo.Accounts` → `lg.OpenAccount`,
`ErrAccountExist` ignored — same idempotent convention as
`ensurePayoutAccounts`). `gofmt`/`go vet` clean; `go build ./...` green;
`go test ./cmd/benefit/... ./internal/workflow/...` green. After the fix
the identical flow completed end-to-end (see `claim-live-2` below).

**Residual risk / follow-up (not fixed here):** the same read-back gap
exists in `cmd/member-svc` and `cmd/contribution` — after a restart their
in-memory engines also forget `member-rsa:*` accounts, so contribution
posting / balance reads will fail closed (`ErrNoAccount` / zero balances)
until accounts are re-opened in-process. Recommend the same boot
rehydration there (or a shared `ledger.RestoreAccounts` helper). Out of
scope for this verification track.

### Verification-enabling change (no production behavior change)

The SLA timers are hardcoded (7d docs, 30d PenCom/RTS, 48h FCY, 365d
liveness cycle + 90d grace) and the CLI dev server has no time-skipping
(libfaketime was built and tested — it does **not** intercept Go binaries'
vDSO clock, confirmed with a test program, so faked-wall-clock was not an
option). Per the task's "shrink it" allowance, `internal/workflow/
workflows.go` gained optional **seconds override fields** on the workflow
inputs (`SettlementSLASec`, `DocsSLASec`, `PenComSLASec`, `ReturnWindowSec`,
`CycleSec`, `GraceSec`) via one `slaOr(default, overrideSec)` helper:
**zero or absent = the production default**, positive = override.
`internal/workflow` tests (testsuite, defaults untouched) stay green; the
override is a verification hook, not a behavior change. Histories below
show the default `604800s`/`720h` timers firing on the unmodified paths.

### Verdict

| Workflow (ID) | Result | Evidence |
|---|---|---|
| `ClaimWorkflow` (`claim-live-2`) | **COMPLETED** `"PAYMENT_INSTRUCTED"` | `InstructCustodianPayment`→`NotifyMember`, Attempt 1 each; claim `clm-2` → `PAYMENT_INSTRUCTED`, ledger `le-1` (`member-rsa:rsa-live-1` dr 5,000,000 / `PAYOUT-CLEARING` cr), audit `claim.payment_instructed` |
| `ClaimWorkflow` reject (`claim-live-reject`) | **COMPLETED** `"REJECTED"` | decision `Approve:false` → `NotifyMember` only, no payment activity |
| `ClaimWorkflow` docs-SLA breach (`claim-live-sla`, `DocsSLASec:20`) | **COMPLETED** `"ESCALATED_DOCS_PENDING"` | `TIMER_FIRED` (no `docs-verified` signal) → `EscalateClaim` Attempt 1 |
| `DeathClaimWorkflow` (`death-live-1`) | **COMPLETED** `"NOK_NOTIFIED"` | full PenCom stage live: `SubmitDeathClaimToPenCas` (PenCas stub receipt `PC-LIVE-0001`, claim → `PENCOM_SUBMITTED`) → `pencom-decision` signal → `PayDeathBenefit` → `NotifyNOK` |
| `DeathClaimWorkflow` PenCom-SLA breach (`death-live-sla`, `PenComSLASec:20`) | **COMPLETED** `"ESCALATED_PENCOM_PENDING"` | application lodged (`PENCOM_SUBMITTED`), no decision → `TIMER_FIRED` → `EscalateDeathClaim` |
| `FCYReturnWorkflow` (`fcy-live-1`) | **COMPLETED** `"RETURNED"` | `InitiateFCYReturn` → member-svc return `INITIATED` + ledger `le-3` → `fcy-returned` signal → `NotifyMember` |
| `FCYReturnWorkflow` SLA breach (`fcy-live-sla`, `ReturnWindowSec:20`) | **COMPLETED** `"SLA_BREACHED"` | `TIMER_FIRED` → `RaiseFCYSLAAlarm`; ledger `le-4` posted, return left `INITIATED` (fail-closed) |
| `LivenessCampaignWorkflow` per-retiree (`liveness-retiree-live-1`, `CycleSec:15,GraceSec:20`) | full cycle + **CONTINUED_AS_NEW** | `Sleep`→`SendLivenessReminder`→grace `TIMER_FIRED`→`SuspendRetiree`→`liveness-done` signal→`ReinstateRetiree`→`ContinueAsNew`; run 2 repeated the cycle (terminated after evidence capture) |
| `TransferWorkflow` RTS-SLA breach (`transfer-live-sla`, `SettlementSLASec:20`) | **FAILED** `"transfer trf-1 exceeded RTS SLA"` | `ValidateTransfer`→`AwaitRTSWindow`→`SubmitToRTS`→`TIMER_FIRED`→`RaiseSLAAlarm`→error return; transfer stays `QUEUED_FOR_CYCLE` (never settled — fail-closed) |

Every activity in every run completed on **Attempt 1** (zero retries, zero
workflow-task failures) except the intentionally-failed pre-fix run.

### Activity chains (event histories)

`claim-live-2` (26 events — default 7-day timer visible on the unmodified
path):

```
 5  TimerStarted startToFire=604800s
 6  Signal docs-verified
10  Signal claim-decision {Approver:bob Approve:true}
14  ActivityTaskScheduled InstructCustodianPayment → Completed
20  ActivityTaskScheduled NotifyMember             → Completed
26  WorkflowExecutionCompleted  Result "PAYMENT_INSTRUCTED"
```

`claim-live-sla` (breach branch):

```
 5  TimerStarted startToFire=20s      (DocsSLASec override)
 6  TimerFired                        (no docs-verified signal)
10  ActivityTaskScheduled EscalateClaim → Completed
16  WorkflowExecutionCompleted  Result "ESCALATED_DOCS_PENDING"
```

`death-live-1` (37 events — full s.8(2) stage):

```
 6  Signal docs-verified          10  Signal claim-decision (approve)
14  Activity SubmitDeathClaimToPenCas → Completed   (PenCas stub accepted
    /v1/pencas/death-benefit-approvals ref=dcl-000001; claim →
    PENCOM_SUBMITTED, receipt PC-LIVE-0001)
21  Signal pencom-decision {Ref:PENCOM-2026-0042 Approved:true}
25  Activity PayDeathBenefit → Completed
31  Activity NotifyNOK → Completed
37  WorkflowExecutionCompleted  Result "NOK_NOTIFIED"
```

Ordering note: the service-side `POST /v1/death-claims/{id}/pencom-decision`
(recorded by carol — dual control vs internal approver bob) executes the
payout inline (`clm-4`, ledger `le-2`, ₦30,000 dr `member-rsa:rsa-dead-1`).
The workflow's `PayDeathBenefit` therefore hit the **409 ALREADY_PAID_OUT →
read-back idempotent path** — worker log:
`[activity] death.payout id=dcl-000001 (idempotent replay,
benefit_claim_id=clm-4)`, Attempt 1. The 4xx-reconciliation logic is
live-proven, exactly as designed for at-least-once delivery.

`fcy-live-sla` / `transfer-live-sla` (breach branches):

```
fcy-live-sla:        InitiateFCYReturn → TimerStarted 20s → TimerFired
                     → RaiseFCYSLAAlarm → Completed Result "SLA_BREACHED"
transfer-live-sla:   ValidateTransfer → AwaitRTSWindow → SubmitToRTS
                     → TimerStarted 20s → TimerFired → RaiseSLAAlarm
                     → WorkflowExecutionFailed "transfer trf-1 exceeded RTS SLA"
```

`liveness-retiree-live-1` run 1 (`--run-id 01a2b31e-…`):

```
 5  TimerStarted 15s (CycleSec)   6  TimerFired
10  Activity SendLivenessReminder → Completed
16  TimerStarted 20s (GraceSec)  17  TimerFired      (no liveness signal)
21  Activity SuspendRetiree → Completed
27  Signal liveness-done
31  Activity ReinstateRetiree → Completed
37  ContinuedAsNew newRun=c554d8a8-…  ← run 2 repeated sleep→remind→
    grace-expiry→suspend (terminated after capture — the cycle is endless
    by design; each run is one 12-month cycle)
```

### Service-side durable evidence (Postgres, tenant t1)

`audit_event` (WORM): full death-claim lifecycle
`death_claim.submitted → docs_verified → approved → pencom_submitted →
pencom_approved` (dcl-000001), `fcy.return.initiated` ×2,
`claim.payment_instructed` (clm-2), and `job.retiree-campaign` ×3 — the
`SuspendRetiree`/`ReinstateRetiree` activities driving the member-svc
campaign engine in executor mode (service-token authenticated, as in Wave
22). Ledger journal: `le-1` (clm-2 payout), `le-2` (death payout clm-4),
`le-3`/`le-4` (FCY returns `fcy:t1|returns|fcyref-{1,2}` — the documented
service-side idempotency keys), all balanced double-entries.

### Deviations / notes

- **One code fix** (ledger account registry rehydration, above) and the
  zero-default SLA-override verification hooks are the only code changes.
  All gates green: `gofmt` clean, `go vet` clean, `go build ./...` green,
  `go test ./cmd/benefit/... ./internal/workflow/...` green.
- SLA escalations/alarms land on notification-svc's in-memory dispatch
  (no provider keys in the sandbox, no notification table) — recorded
  evidence is the completed activity (Attempt 1) + event history; the
  workflows deliberately ignore alarm failures (best-effort).
- The PenCas channel was a local stub, not PenCom; the client's
  fail-closed receipt validation (2xx + receipt_id + ACCEPTED + echoed
  envelope SHA-256) was exercised against it. A 503 `RAIL_UNCONFIGURED`
  run was not repeated here (documented fail-closed path, and the retry
  semantics of 5xx were already proven live in the failure-mode pass).
- `claim-live-1` (pre-fix failure) and `clm-1` (its claim, still
  `APPROVED` with the compensation alert sent) were left as-is — the
  fail-closed behavior preserved all state for ops replay, as designed.
- Builds were taken from the shared workspace; concurrent tracks had
  unrelated in-flight edits (frontend/notification/transfer), none in
  `cmd/benefit` or `internal/workflow` beyond this pass's changes.
- All processes (dev server, worker, services, PenCas stub) were started
  and killed by PID for this pass.

---

## Worker tuning knobs (Wave 31, LIVE measured) — 2026-12-27

`cmd/worker` now builds its `worker.Options` from the environment via
`internal/workflow/worker_options.go` (`WorkerOptionsFromEnv` +
`ApplyStickyCacheSizeFromEnv`). Unset env reproduces the SDK defaults
byte-for-byte; malformed values fail closed to the defaults with a
logged warning.

| Env knob | Maps to | Default (= SDK v1.29.1) |
|---|---|---|
| `TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND` | `worker.Options.TaskQueueActivitiesPerSecond` (per-worker activity rate on this task queue; 0 = unlimited) | `0` (unlimited) |
| `TEMPORAL_WORKFLOW_POLLERS` | `MaxConcurrentWorkflowTaskPollers` | `2` |
| `TEMPORAL_ACTIVITY_POLLERS` | `MaxConcurrentActivityTaskPollers` | `2` |
| `TEMPORAL_STICKY_CACHE_SIZE` | `worker.SetStickyWorkflowCacheSize` (process-GLOBAL — applied before the first worker starts; the cache is shared process-wide in SDK v1.29.1) | `10000` |

Guidance: poller counts are the first knob for activity throughput
(long-poll concurrency — with 2 pollers the worker fetches at most 2
activity tasks per round-trip latency window). The rate limit is a
SHIELD knob: set it to protect the HTTP services the activities call
from retry storms. The sticky cache trades memory for replay avoidance;
lower it on memory-constrained workers.

### Live measurement (Temporal dev server 1.27.1, in-memory sqlite, this sandbox)

`internal/workflow/live_throughput_test.go`
(`TestLiveWorkerPollerThroughput`, gated on `TEMPORAL_LIVE_ADDR`,
skipped hermetically): 60 workflow executions × 10 sequential no-op
activities = 600 activity executions per phase, same server, same code
path, only poller counts changed:

| Run | Default pollers (2/2) | Tuned pollers (8/8) | Speedup |
|---|---|---|---|
| 1 | 92.5 activities/s | 301.9 activities/s | **3.26×** |
| 2 | 150.5 activities/s | 368.9 activities/s | **2.45×** |

Honest caveats: single-node `start-dev` with in-memory sqlite on a
shared sandbox (run-to-run variance is large, as the two runs show);
no-op activities measure the dispatch path, not real HTTP work — real
activities bottleneck on the called services, where poller tuning
matters less and `TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND` matters
more. Direction and rough magnitude are the takeaways, not the absolute
numbers.

The rate-limit knob was also verified LIVE: `cmd/worker` booted with
`TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND=500` (plus
`TEMPORAL_WORKFLOW_POLLERS=4 TEMPORAL_ACTIVITY_POLLERS=8
TEMPORAL_STICKY_CACHE_SIZE=2048`) against the dev server;
`temporal task-queue describe` reported the activity poller's
`RatePerSecond` as **500** — the env value reached the server.

### Failure-mode regression (this wave)

The proven Wave-22 live failure behaviours (activity retry/exhaust/
recover, duplicate-start dedup, worker kill → durable resume) depend on
code this wave did not touch (`activities.go` retry classification,
`starter.go` dedup mapping, `workflows.go` selector/timer logic). Their
unit coverage was re-run and stays green:
`go test ./internal/workflow/...` (testsuite retry/SLA/dedup suites).
No behaviour change beyond worker construction options.

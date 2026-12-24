# Scheduling & Durable Workflows (Waves 5–6)

This document covers two production-hardening tracks: multi-replica
scheduler failover (`cmd/scheduler`) and the Temporal production wiring
(`internal/workflow`, `cmd/worker`, `cmd/transfer`, `cmd/member-svc`).
Wave 6 replaced the structured-log activity stubs with real HTTP clients
and flipped the liveness campaign so the workflow is the executor.

## 1. Scheduler leader election (multi-replica safe)

Running two `cmd/scheduler` replicas against one Postgres no longer
double-fires jobs.

- **Mechanism**: a session-scoped Postgres advisory lock,
  `pg_try_advisory_lock(hashtext($lockName))`, default lock name
  `pfaengine-scheduler` (override: `SCHEDULER_LOCK_NAME`). Replicas of one
  deployment share the name; separate deployments must not.
- **Failover**: the lock dies with the holder's DB session (crash, kill,
  network partition) — no TTL, no fencing tokens. Standby replicas poll
  (`retry`, 2s default) and take over automatically.
- **Gating**: a replica fires a cron tick only while `Elector.Holds()` is
  true. While holding, the elector heartbeats every 5s **verifying the lock
  on its own session** (`pg_locks` + `pg_backend_pid()`) — a bare
  `SELECT 1` would be retried by database/sql on a fresh connection after
  `driver.ErrBadConn` and could falsely report health while the
  session-scoped lock is already gone.
- **Single-instance mode**: `DATABASE_URL` unset → no elector, every tick
  fires, in-memory ledger only (unchanged Wave-3 behavior, logged at boot).
- **Attribution**: each replica records its identity in
  `job_run.summary.scheduler_instance` (`INSTANCE_ID`, else `HOSTNAME`).
  No schema change — the summary JSONB carries it.

### Atomic single-run guard

The old check-then-insert raced under READ COMMITTED (two transactions
could both pass the `NOT EXISTS` check). The guard is now ONE statement:

```sql
INSERT INTO job_run (tenant_id, job, started_at, summary)
SELECT $1, $2, $3, $4::jsonb
WHERE pg_try_advisory_xact_lock(hashtext('pfaengine-job-run:' || $2))
  AND NOT EXISTS (SELECT 1 FROM job_run WHERE job = $2 AND finished_at IS NULL)
RETURNING id;
```

The per-job advisory **transaction** lock serializes concurrent guard
attempts; the loser skips its tick (correct: the winner is running that job
right now). Zero rows returned ⇒ skip.

**Optional hardening for the schema owner (db/, Track D)** — makes the
race impossible even without the advisory xact lock; may replace the
existing non-unique `job_run_running_idx`:

```sql
CREATE UNIQUE INDEX IF NOT EXISTS job_run_one_running_per_job
    ON job_run (job) WHERE finished_at IS NULL;
```

Not required for correctness today: leader election serializes replicas,
and the xact lock serializes any residual concurrency.

## 2. Temporal production wiring (graceful degradation)

`internal/workflow/starter.go` adds `Starter` / `StarterFromEnv()`:

- `TEMPORAL_HOST_PORT` unset ⇒ starter is **nil** ⇒ workflow enqueue is
  disabled and the direct in-process path remains the default everywhere.
- Lazy dial with a 5s timeout; dial failures are cached for 30s
  (`RetryAfter`) so a down Temporal server costs one fast error per caller
  instead of a blocking dial per request. Callers always degrade.
- **Money paths never hard-depend on Temporal.**

### Workflow start matrix

| Trigger | Workflow | Deterministic ID | Fallback |
|---|---|---|---|
| `cmd/transfer` `POST /v1/transfers` (initiation) | `TransferWorkflow` | `transfer:{transferID}` | enqueue error logged; 201 + in-process state machine unaffected |
| `cmd/member-svc` `POST /api/v1/jobs/retiree-campaign` | `LivenessCampaignWorkflow` (batch mode) | `liveness-campaign:{tenant}:{YYYY-MM-DD}` | direct in-process campaign runs when Temporal is unset or the enqueue fails |

Notes:

- **Wave 6 flip: the campaign workflow is now the EXECUTOR.** When
  `TEMPORAL_HOST_PORT` is set, `POST /api/v1/jobs/retiree-campaign`
  enqueues `LivenessCampaignWorkflow` and returns
  `{executor:"workflow", workflow_id}`; the workflow's
  `RunRetireeCampaign` activity calls the SAME route back with the
  `X-Workflow-Executor: direct` marker, which forces the direct
  in-process run (the marker skips the re-enqueue, so there is no
  recursion; the summary then reads `executor:"workflow-callback"`).
  When Temporal is unset or the enqueue fails, the direct path runs and
  the summary reads `executor:"direct"`.
  **Deployment requirement**: with `TEMPORAL_HOST_PORT` set, `cmd/worker`
  must be running — the route acknowledges the enqueue, so a missing
  worker means the campaign is queued but never executes (watch the
  worker's activity logs / Temporal visibility for stuck runs).
- **Exactly-once honesty**: Temporal dedupes *orchestration* via the
  deterministic workflow IDs (`WorkflowIDReusePolicy: REJECT_DUPLICATE`;
  a duplicate start returns `WorkflowExecutionAlreadyStarted`, treated as
  success). Activities execute at-least-once; campaign double-execution
  is safe because `retiree.Register.Campaign()` is a **derived-state
  transition** (GRACE/SUSPENDED/NOK re-derived from liveness timestamps,
  events emitted only on status change), never an event log — a retry or
  a direct+workflow double run converges to the same state with no
  double suspension and no double payroll effect.

## 3. Real activities (Wave 6)

`internal/workflow/activities.go` implements every activity as a bounded
HTTP client call to the owning service (`Activities` built by
`ActivitiesFromEnv()` in `cmd/worker`; zero-value `Activities{}` remains
the structured-log stub mode used by the workflow testsuite).

| Activity | Target | Retry classification |
|---|---|---|
| `ValidateTransfer` | `GET $TRANSFER_SERVICE_URL/v1/transfers/{id}` | 404/4xx → non-retryable; 5xx/network → retryable |
| `AwaitRTSWindow` | `GET $TRANSFER_SERVICE_URL/healthz` (reachability probe; the window itself is enforced server-side by submit-cycle) | retryable on failure |
| `SubmitToRTS` | `POST $TRANSFER_SERVICE_URL/v1/transfers/{id}/submit-cycle` | 4xx → non-retryable, **read-back idempotency**: state `SUBMITTED_TO_RTS`/`QUEUED_FOR_CYCLE` ⇒ duplicate ⇒ success |
| `SettleTransferValue` (money) | `POST $TRANSFER_SERVICE_URL/v1/transfers/{id}/settle` | fail-closed; 4xx → non-retryable with read-back (`SETTLED`/`NOTIFIED` ⇒ success) |
| `InstructCustodianPayment` (money) | `POST $BENEFIT_SERVICE_URL/v1/claims/{id}/instruct-payment` | fail-closed; 4xx → non-retryable with read-back (`PAYMENT_INSTRUCTED`/`PAID` ⇒ success) |
| `PayDeathBenefit` (money) | `POST $BENEFIT_SERVICE_URL/v1/death-claims/{id}/approve` | fail-closed; 4xx → non-retryable with read-back (`benefit_claim_id` set ⇒ success). Wave 8: executes the payout only after the claim is `PENCOM_APPROVED` — before that the route answers a clear 409 |
| `SubmitDeathClaimToPenCas` (Wave 8, G4) | `POST $BENEFIT_SERVICE_URL/v1/death-claims/{id}/pencom-submit` | fail-closed: an unconfigured PenCas channel answers **503 `RAIL_UNCONFIGURED`** (5xx ⇒ Temporal retries with backoff; the claim stays blocked pre-payout); 4xx → non-retryable with read-back (`PENCOM_SUBMITTED`/`PENCOM_APPROVED` ⇒ success) |
| `RunRetireeCampaign` | `POST $MEMBER_SERVICE_URL/api/v1/jobs/retiree-campaign` with `X-Workflow-Executor: direct` | 4xx → non-retryable; 5xx/network → retryable |
| `SuspendRetiree` / `ReinstateRetiree` | same campaign route (member-svc exposes no finer-grained retiree endpoints; the engine re-derives per-retiree state idempotently) | as above |
| `SendLivenessReminder` | `POST $NOTIFICATION_SERVICE_URL/v1/notifications/send` (`liveness-reminder` template) | 4xx → non-retryable; 5xx/network → retryable |
| `NotifyMember` / `NotifyNOK` / `RaiseSLAAlarm` / `RaiseFCYSLAAlarm` / `EscalateClaim` / `EscalateDeathClaim` / `CompensateClaimApproval` | `POST $NOTIFICATION_SERVICE_URL/v1/notifications/send` | best-effort (workflows ignore failures); 4xx → non-retryable |
| `InitiateFCYReturn` (money) | `POST $MEMBER_SERVICE_URL/api/v1/fcy/returns` (Wave 7 FCY surface, docs/FCY.md) | fail-closed; 4xx → non-retryable with read-back (`GET /api/v1/fcy/returns/{ref}` state `INITIATED`/`RETURNED` ⇒ success) |

Notification templates (`member-notification`, `nok-notification`,
`sla-alarm`) must be registered in `cmd/notification` deployments; until
then those activities return a non-retryable error that the workflows
deliberately tolerate (they are all best-effort steps). Money/state
activities never depend on notification templates.

### Service-to-service auth (`internal/svctoken`, Wave 6)

- Worker → service calls carry a short-lived (5 min) HMAC bearer token
  minted per call by `svctoken.Issuer`: the exact token format
  `authn.Service` issues at login
  (`base64url(claims).base64url(HMAC-SHA256(claims, secret))`), so every
  service verifies it with its existing `authn.NewVerifier(SIGNING_SECRET)`
  chain — no service-side change.
- Claims: `Subject`/`Actor` = `WORKER_SERVICE_ACCOUNT` (default
  `svc-temporal-worker`), `Roles = [OPS, SERVICE]` — `OPS` passes the
  staff gates (`HasStaffRole`) benefit-svc enforces on mutating routes;
  `SERVICE` marks the machine identity in audit trails.
- Secret resolution is fail-closed and mirrors
  `httpsrv.SecretFromEnv`: `SIGNING_SECRET` is required unless
  `AUTH_DEV_MODE=true`, in which case the shared dev default
  (`dev-signing-secret-0123456789`) is used — consistent with the
  services' own dev mode. In strict mode without a secret the issuer is
  absent, calls go out unsigned, and services reject them 401 (still
  fail-closed, never silently trusted).

### wf-smoke (Wave 6)

`cmd/wf-smoke` now requires the transfer service reachable
(`TRANSFER_SERVICE_URL`, default `http://localhost:8093`) in addition to
Temporal on `localhost:7233`, and creates the transfer via the service
API before starting `TransferWorkflow` — `ValidateTransfer` is a real
`GET /v1/transfers/{id}` now, so the transfer must exist. A workflow
failure is reported (exit 1) with the activity error instead of a panic;
a missing notification service is tolerated (member notification is
best-effort).

### Env reference

| Var | Default | Effect |
|---|---|---|
| `TEMPORAL_HOST_PORT` | unset | enables enqueue; unset ⇒ direct path only |
| `TEMPORAL_NAMESPACE` | `default` | Temporal namespace |
| `TEMPORAL_TASK_QUEUE` | `pfaengine-core` | task queue (must match `cmd/worker`) |
| `SCHEDULER_LOCK_NAME` | `pfaengine-scheduler` | scheduler advisory-lock name |
| `INSTANCE_ID` | `$HOSTNAME` | scheduler replica identity in `job_run` summaries |
| `TRANSFER_SERVICE_URL` | `http://localhost:8093` | transfer activities base URL (worker) |
| `BENEFIT_SERVICE_URL` | `http://localhost:8092` | claim/death-claim activities base URL |
| `MEMBER_SERVICE_URL` | `http://localhost:8096` | campaign activities base URL |
| `NOTIFICATION_SERVICE_URL` | `http://localhost:8089` | reminder/alert activities base URL |
| `SIGNING_SECRET` | required (strict mode) | HMAC secret shared with services for `svctoken` service tokens |
| `WORKER_SERVICE_ACCOUNT` | `svc-temporal-worker` | subject/actor of service tokens |

## 4. Death-claim PenCom stage (Wave 8, G4)

`DeathClaimWorkflow` gained the PRA 2014 s.8(2) PenCom approval stage
between internal maker-checker approval and payout — death-benefit
applications are **not** covered by the PenCom delegated-approvals
circular (1 Jun 2025):

```
SUBMITTED → DOCS_VERIFIED → (decision signal)
  ├─ reject → REJECTED → NotifyNOK
  └─ approve → APPROVED
       → PENCOM_SUBMITTING  (SubmitDeathClaimToPenCas activity —
       │   benefit-svc forwards the application over the unified PenCas
       │   channel; unconfigured channel ⇒ 503 RAIL_UNCONFIGURED, a 5xx,
       │   so Temporal retries and the claim stays blocked pre-payout)
       → PENCOM_SUBMITTED → (pencom-decision signal, 30-day SLA)
            ├─ SLA breach → ESCALATED_PENCOM_PENDING (no payout)
            ├─ reject → PENCOM_REJECTED → NotifyNOK
            └─ approve → PENCOM_APPROVED → PayDeathBenefit → PAID
                 → NotifyNOK → NOK_NOTIFIED
```

- New signal `pencom-decision` carrying `PenComDecision{Ref, Approved,
  Reason}` — the empty-Ref check distinguishes an SLA timer fire from a
  real decision.
- `PayDeathBenefit` still posts to `/v1/death-claims/{id}/approve`; the
  benefit-svc route now executes the payout only when the claim is
  `PENCOM_APPROVED` (or a pre-delegation legacy claim), returning a clear
  409 before that — so the workflow cannot outrun the regulator.
- Workflow input (`DeathClaimInput`) is unchanged; only the internal
  state machine and the activity set grew, so in-flight histories remain
  compatible and `register.go` stays compile-green.

# Scheduling & Durable Workflows (Wave 5)

This document covers two production-hardening tracks: multi-replica
scheduler failover (`cmd/scheduler`) and the Temporal production wiring
(`internal/workflow`, `cmd/worker`, `cmd/transfer`, `cmd/member-svc`).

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
| `cmd/member-svc` `POST /api/v1/jobs/retiree-campaign` | `LivenessCampaignWorkflow` | `liveness-campaign:{tenant}:{YYYY-MM-DD}` | direct in-process campaign always runs (system of record); enqueue failure logged + annotated |

Notes:

- **member-svc campaign runs BOTH paths when Temporal is enabled.** The
  direct campaign is the system of record (the workflow activities are
  still structured-log stubs in this wave), so short-circuiting it would
  stop retiree suspensions — a money-path regression. The workflow start is
  durable tracking; once real activities land, the direct path can be
  demoted to fallback-only. The summary carries `workflow_id` on success.
- **Exactly-once honesty**: Temporal dedupes *orchestration* via the
  deterministic workflow IDs (`WorkflowIDReusePolicy: REJECT_DUPLICATE`;
  a duplicate start returns `WorkflowExecutionAlreadyStarted`, treated as
  success). Activities still execute at-least-once — the real
  exactly-once guards remain activity-level idempotency keys (ledger
  references, statement doc keys, payroll run IDs).
- `cmd/wf-smoke` still targets a live server directly and is unchanged.

### Env reference

| Var | Default | Effect |
|---|---|---|
| `TEMPORAL_HOST_PORT` | unset | enables enqueue; unset ⇒ direct path only |
| `TEMPORAL_NAMESPACE` | `default` | Temporal namespace |
| `TEMPORAL_TASK_QUEUE` | `pfaengine-core` | task queue (must match `cmd/worker`) |
| `SCHEDULER_LOCK_NAME` | `pfaengine-scheduler` | scheduler advisory-lock name |
| `INSTANCE_ID` | `$HOSTNAME` | scheduler replica identity in `job_run` summaries |

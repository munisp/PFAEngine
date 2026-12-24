-- 0014_scheduler.sql — Wave-3 scheduler job-run ledger.
--
-- One row per job execution by cmd/scheduler. A row with finished_at NULL
-- marks a run still in flight (single-run guard across restarts); ok /
-- summary / error capture the outcome so no job fails silently.

CREATE TABLE IF NOT EXISTS job_run (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   TEXT        NOT NULL DEFAULT 'default',
    job         TEXT        NOT NULL,
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ,
    ok          BOOLEAN     NOT NULL DEFAULT FALSE,
    summary     JSONB,
    error       TEXT
);

CREATE INDEX IF NOT EXISTS job_run_job_started_idx ON job_run (job, started_at DESC);
CREATE INDEX IF NOT EXISTS job_run_running_idx     ON job_run (job) WHERE finished_at IS NULL;

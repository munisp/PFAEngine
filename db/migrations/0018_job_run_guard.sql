-- Wave 6 (scheduler hardening): belt-and-braces uniqueness for the
-- Wave-5 atomic run guard. The guard's single-statement
-- INSERT ... SELECT ... WHERE pg_try_advisory_xact_lock(...) AND NOT EXISTS
-- already serializes concurrent starters; this partial unique index makes a
-- second UNFINISHED run per job impossible even if the guard SQL is ever
-- bypassed by a future code path. Idempotent.
CREATE UNIQUE INDEX IF NOT EXISTS job_run_one_running_per_job
    ON job_run (job)
    WHERE finished_at IS NULL;

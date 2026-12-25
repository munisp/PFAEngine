-- 0029_autopay.sql — Wave 13 Track D: standing micro-debit (autopay)
-- plans + run ledger (C1 funded-account activation).
--
-- Context: only ~7.6% of PPP/micro-pension RSAs are FUNDED; PenCom +
-- operators committed to 3M new funded RSAs by 2027. The platform
-- already has instant rails (Paystack/OPay/NIP via internal/vendors) and
-- instant top-ups (internal/contribution/instant.go + 0022). What was
-- missing is the STANDING debit: a member opts into an automatic
-- recurring contribution (₦100 daily / ₦500 weekly style — amount +
-- frequency + rail) that a scheduler-driven job executes by creating one
-- instant top-up per due run (idempotent ref autopay:{plan}|{yyyymmdd}).
--
-- autopay_plan is the member's mandate (mutable operational state, like
-- group_life_policy in 0025 — deliberately NOT WORM; the money truth
-- stays in the WORM ledger via the instant top-up settlement posting
-- ref "instant:{rail-reference}"). autopay_run is the per-due-date
-- execution record (idempotency + audit anchor for the rail instruction;
-- one row per (tenant, plan, run_on) makes a job re-run a no-op).
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS autopay_plan (
    tenant_id    TEXT NOT NULL,
    id           TEXT NOT NULL,              -- ap-<n>, engine-assigned, globally unique (the rail ref embeds it)
    member_id    TEXT NOT NULL,
    amount_kobo  BIGINT NOT NULL CHECK (amount_kobo > 0), -- engine enforces >= ₦100 (10000 kobo)
    frequency    TEXT NOT NULL CHECK (frequency IN ('DAILY','WEEKLY','MONTHLY')),
    weekday      INT CHECK (weekday BETWEEN 0 AND 6),     -- time.Weekday (Sunday=0); WEEKLY only, else NULL
    monthday     INT CHECK (monthday BETWEEN 1 AND 31),   -- MONTHLY only, else NULL; clamped to the month length at schedule time
    rail         TEXT NOT NULL,              -- paystack | opay | nip (same rails as instant top-ups)
    rail_ref     TEXT NOT NULL DEFAULT '',   -- saved instrument ref (token/authorization ref); '' = none
    status       TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','PAUSED','CANCELLED')),
    next_run_on  DATE NOT NULL,              -- next scheduled debit date (UTC day)
    last_run_at  TIMESTAMPTZ,                -- last SETTLED run; NULL until the first settlement
    fail_count   INT NOT NULL DEFAULT 0,     -- consecutive debit failures; engine auto-PAUSEs at 3
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- The daily job's due-plan scan.
CREATE INDEX IF NOT EXISTS autopay_plan_due_idx
    ON autopay_plan (status, next_run_on);

-- Member self-service listing.
CREATE INDEX IF NOT EXISTS autopay_plan_member_idx
    ON autopay_plan (tenant_id, member_id);

CREATE TABLE IF NOT EXISTS autopay_run (
    tenant_id      TEXT NOT NULL,
    plan_id        TEXT NOT NULL,
    run_on         DATE NOT NULL,            -- the scheduled debit date this run covers
    status         TEXT NOT NULL DEFAULT 'INITIATED' CHECK (status IN ('INITIATED','SETTLED','FAILED')),
    instant_ref    TEXT NOT NULL,            -- autopay:{plan}|{yyyymmdd} — the instant top-up reference
    amount_kobo    BIGINT NOT NULL CHECK (amount_kobo > 0),
    failure_reason TEXT,                     -- rail/initiation failure reason on FAILED
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, plan_id, run_on)
);

-- Idempotency/recon anchor: one instant top-up reference per run (plan
-- ids are globally unique, so a ref cannot collide across tenants).
CREATE UNIQUE INDEX IF NOT EXISTS autopay_run_ref_uniq
    ON autopay_run (tenant_id, instant_ref);

-- Boot rehydration + reconciliation scans per tenant.
CREATE INDEX IF NOT EXISTS autopay_run_status_idx
    ON autopay_run (tenant_id, status);

COMMENT ON TABLE autopay_plan IS
    'Wave 13 Track D: standing micro-debit mandates (C1 funded-account activation). Not WORM: operational mandate state; money lives in the WORM ledger via instant top-up settlement (ref instant:autopay:{plan}|{yyyymmdd}).';
COMMENT ON TABLE autopay_run IS
    'Wave 13 Track D: one execution record per due debit date — the idempotency + audit anchor for the rail instruction (PK blocks double-debit on job re-run).';

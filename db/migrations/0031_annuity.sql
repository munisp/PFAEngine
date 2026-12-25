-- 0031_annuity.sql — Wave 13 Track F: annuity marketplace quote register
-- + programmed-withdrawal autopay (drawdown payout) schedules (C3
-- retirement-income marketplace).
--
-- Context: at retirement a CPS member chooses between programmed
-- withdrawal (PW — the PFA keeps the pot and pays a monthly draw) and a
-- life annuity from a NAICOM-licensed insurer (PRA 2014 s.7(1)). No
-- Nigerian PFA today offers an annuity COMPARISON marketplace, nor an
-- automatic PW payout calendar. This migration backs both:
--
--   annuity_quote        staff-maintained register of insurer quotes:
--                        the monthly income (kobo) per ₦1,000,000 of
--                        purchase price, quoted by age band / sex /
--                        guarantee period, with an effectiveness window
--                        and ACTIVE | WITHDRAWN lifecycle. The register
--                        is ILLUSTRATIVE comparison data only — quotes
--                        are indicative insurer offers, not binding
--                        rates (the member-facing comparison response
--                        always carries illustrative_only=true).
--
--   withdrawal_schedule  a retiree's opt-in automatic monthly drawdown
--                        payout calendar: FIXED_AMOUNT (amount_kobo) or
--                        PCT_BALANCE (pct_mille per-mille of the RSA
--                        balance, e.g. 5‰/mo), paid on monthday (1–28,
--                        so every month has the day — a 31st mandate
--                        clamps naturally) to a saved bank reference.
--                        The scheduler-driven autopay-calendar-run job
--                        executes due schedules through the retiree
--                        payout ledger path (idempotent ref
--                        autopay-cal:{schedule}|{yyyymm}).
--
--   withdrawal_schedule_run
--                        one execution record per (schedule, due month):
--                        the idempotency + audit anchor for the ledger
--                        posting (mirrors autopay_run in 0029). The PK
--                        blocks a double payout on job re-run.
--
-- annuity_quote / withdrawal_schedule are mutable operational state
-- (deliberately NOT WORM, like autopay_plan in 0029); the money truth
-- stays in the WORM ledger via the payout posting reference.
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS annuity_quote (
    tenant_id                      TEXT NOT NULL,
    id                             TEXT NOT NULL,      -- aq-<n>, engine-assigned
    insurer_name                   TEXT NOT NULL,
    insurer_licence                TEXT NOT NULL,      -- NAICOM licence number (validated non-empty by the engine)
    product_name                   TEXT NOT NULL,
    min_age                        INT NOT NULL CHECK (min_age > 0),
    max_age                        INT NOT NULL CHECK (max_age >= min_age),
    sex                            TEXT NOT NULL DEFAULT 'ANY' CHECK (sex IN ('M','F','ANY')),
    guarantee_years                INT NOT NULL DEFAULT 0 CHECK (guarantee_years >= 0),
    -- Monthly income in kobo per 1,000,000 kobo of purchase price; the
    -- comparison estimate scales linearly:
    --   monthly_income = MulKobo(purchase_kobo, rate, 1_000_000).
    monthly_income_per_million_kobo BIGINT NOT NULL CHECK (monthly_income_per_million_kobo > 0),
    effective_from                 DATE NOT NULL,
    effective_to                   DATE,               -- NULL = open-ended
    status                         TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','WITHDRAWN')),
    created_at                     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- The comparison scan: ACTIVE quotes currently in force.
CREATE INDEX IF NOT EXISTS annuity_quote_active_idx
    ON annuity_quote (status, effective_from);

CREATE TABLE IF NOT EXISTS withdrawal_schedule (
    tenant_id    TEXT NOT NULL,
    id           TEXT NOT NULL,              -- ws-<n>, engine-assigned
    member_id    TEXT NOT NULL,
    kind         TEXT NOT NULL CHECK (kind IN ('FIXED_AMOUNT','PCT_BALANCE')),
    amount_kobo  BIGINT CHECK (amount_kobo > 0),  -- FIXED_AMOUNT only, else NULL
    pct_mille    INT CHECK (pct_mille BETWEEN 1 AND 1000), -- PCT_BALANCE only, else NULL; per-mille of the RSA balance (5 = 5‰/mo)
    monthday     INT NOT NULL CHECK (monthday BETWEEN 1 AND 28), -- every month has days 1-28: no clamping ever
    bank_ref     TEXT NOT NULL,              -- payout bank reference (account/wallet ref)
    status       TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','PAUSED','CANCELLED')),
    next_run_on  DATE NOT NULL,              -- next scheduled payout date (UTC day)
    last_run_at  TIMESTAMPTZ,                -- last PAID run; NULL until the first payout
    fail_count   INT NOT NULL DEFAULT 0,     -- consecutive payout failures; engine auto-PAUSEs at 3
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    -- Exactly one of amount_kobo / pct_mille per kind (engine-enforced
    -- too; the CHECK is the last line of defence).
    CONSTRAINT withdrawal_schedule_kind_fields CHECK (
        (kind = 'FIXED_AMOUNT' AND amount_kobo IS NOT NULL AND pct_mille IS NULL) OR
        (kind = 'PCT_BALANCE' AND pct_mille IS NOT NULL AND amount_kobo IS NULL)
    )
);

-- The daily job's due-schedule scan.
CREATE INDEX IF NOT EXISTS withdrawal_schedule_due_idx
    ON withdrawal_schedule (status, next_run_on);

-- Member self-service listing.
CREATE INDEX IF NOT EXISTS withdrawal_schedule_member_idx
    ON withdrawal_schedule (tenant_id, member_id);

CREATE TABLE IF NOT EXISTS withdrawal_schedule_run (
    tenant_id      TEXT NOT NULL,
    schedule_id    TEXT NOT NULL,
    run_on         DATE NOT NULL,            -- the scheduled payout date this run covers
    period         TEXT NOT NULL,            -- YYYY-MM of run_on (the {yyyymm} ref component)
    status         TEXT NOT NULL DEFAULT 'INITIATED' CHECK (status IN ('INITIATED','PAID','FAILED')),
    ledger_ref     TEXT NOT NULL,            -- autopay-cal:{schedule}|{yyyymm} — the WORM ledger posting reference
    -- Attempted payout; >= 0 (not > 0) so a platform-gap failure on a
    -- PCT_BALANCE schedule — balance unknowable, amount computes to 0 —
    -- can still be recorded FAILED; real payouts are always > 0 (the
    -- engine fail-closes a zero computed payout as INSUFFICIENT_FUNDS).
    amount_kobo    BIGINT NOT NULL CHECK (amount_kobo >= 0),
    failure_reason TEXT,                     -- payout failure reason on FAILED
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, schedule_id, run_on)
);

-- Idempotency/recon anchor: one ledger reference per run (schedule ids
-- are globally unique, so a ref cannot collide across tenants).
CREATE UNIQUE INDEX IF NOT EXISTS withdrawal_schedule_run_ref_uniq
    ON withdrawal_schedule_run (tenant_id, ledger_ref);

-- Boot rehydration + reconciliation scans per tenant.
CREATE INDEX IF NOT EXISTS withdrawal_schedule_run_status_idx
    ON withdrawal_schedule_run (tenant_id, status);

COMMENT ON TABLE annuity_quote IS
    'Wave 13 Track F: staff-maintained insurer annuity quote register (C3 marketplace). ILLUSTRATIVE comparison data only — monthly kobo income per 1,000,000 kobo purchase by age band/sex/guarantee; not a binding offer.';
COMMENT ON TABLE withdrawal_schedule IS
    'Wave 13 Track F: retiree opt-in programmed-withdrawal autopay calendar (monthly drawdown payout). Not WORM: operational mandate state; money lives in the WORM ledger via ref autopay-cal:{schedule}|{yyyymm}.';
COMMENT ON TABLE withdrawal_schedule_run IS
    'Wave 13 Track F: one execution record per due payout month — the idempotency + audit anchor for the payout ledger posting (PK blocks double payout on job re-run).';

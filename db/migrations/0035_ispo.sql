-- 0035_ispo.sql — ISPO (Irrevocable Standing Payment Order) register +
-- monthly deduction schedule (Wave 15 Track C, NFR-10 durability).
--
-- An ISPO is a standing order signed by an employer (typically a state
-- government, e.g. Ondo State under its amended pension law) instructing
-- deduction of pension contributions AT SOURCE from its allocations
-- (e.g. FAAC) and payment directly to the pension infrastructure. The
-- platform had no durable register of these instruments and no monthly
-- deduction schedule: shortfalls were invisible until they surfaced as
-- unexplained contribution gaps, and the PRA s.11 penalty machinery had
-- no structured provenance for ISPO-driven arrears.
--
-- This migration adds:
--
--   ispo_instrument — the standing-order register. One ACTIVE instrument
--   per employer (enforced in the engine, NOT by unique index, so the
--   supersession chain stays auditable): registering a replacement
--   atomically REVOKES the prior ACTIVE row. kind is FIXED_AMOUNT
--   (fixed monthly deduction in amount_kobo) or SCHEDULE_LINKED (the
--   monthly deduction derives from the employer's payroll schedule via
--   payroll_schedule_ref; amount_kobo stays NULL). registered_by records
--   the registrar so the waiver dual-control (waver != registrar, the
--   PCC maker-checker rule) is durable.
--
--   ispo_deduction — the monthly deduction schedule, keyed
--   (tenant, instrument, period YYYY-MM). Status lifecycle: EXPECTED
--   (generated; a SCHEDULE_LINKED generation with no payroll data lands
--   EXPECTED with expected_kobo=0 and a data_gap shortfall_reason —
--   fail-closed honesty, never a vacuous zero) -> EXECUTED (remitted in
--   full, ledger_ref points at the idempotent posting
--   "ispo:{employer}|{period}|{instrument}": Dr faac-clearing:{employer}
--   / Cr contribution-suspense:{employer}) | PARTIAL (some remitted) |
--   SHORTFALL (zero remittance or late execution — flagged employer
--   arrears of ISPO provenance; the actual PRA s.11 penalty accrual
--   stays in the existing jobPenaltiesAccrue path over recon defaults,
--   this row is the compliance flag, not the charge) | WAIVED (staff
--   waiver under dual control; waived_by records the waver).
--
-- Money is integer kobo (DA-03). Deliberately NOT a WORM table: this is
-- operational compliance state (like group_life_policy in 0025), mutated
-- by supersede/suspend/revoke/execute/waive transitions. Idempotent:
-- CREATE TABLE / INDEX IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS ispo_instrument (
    tenant_id            TEXT NOT NULL,
    id                   TEXT NOT NULL,
    employer_id          TEXT NOT NULL,
    issuer_ref           TEXT NOT NULL,           -- standing-order reference issued by the employer
    kind                 TEXT NOT NULL
                         CHECK (kind IN ('FIXED_AMOUNT', 'SCHEDULE_LINKED')),
    amount_kobo          BIGINT CHECK (amount_kobo > 0), -- FIXED_AMOUNT only; NULL when SCHEDULE_LINKED
    payroll_schedule_ref TEXT,                    -- SCHEDULE_LINKED only; NULL when FIXED_AMOUNT
    status               TEXT NOT NULL DEFAULT 'ACTIVE'
                         CHECK (status IN ('ACTIVE', 'SUSPENDED', 'REVOKED')),
    signed_on            DATE NOT NULL,           -- date the employer signed the standing order
    effective_from       DATE NOT NULL,           -- deduction start date
    revoked_on           DATE,                    -- NULL while ACTIVE/SUSPENDED
    registered_by        TEXT,                    -- staff registrar (waiver dual-control: waver != registrar)
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    CHECK (effective_from >= signed_on),
    CHECK ((kind = 'FIXED_AMOUNT'    AND amount_kobo IS NOT NULL AND payroll_schedule_ref IS NULL) OR
           (kind = 'SCHEDULE_LINKED' AND amount_kobo IS NULL AND payroll_schedule_ref IS NOT NULL))
);

-- Active-instrument lookup per employer (register route, period
-- generation, compliance report all filter (tenant, employer, status)).
CREATE INDEX IF NOT EXISTS ispo_instrument_employer_idx
    ON ispo_instrument (tenant_id, employer_id, status);

CREATE TABLE IF NOT EXISTS ispo_deduction (
    tenant_id        TEXT NOT NULL,
    instrument_id    TEXT NOT NULL,
    period           TEXT NOT NULL CHECK (period ~ '^\d{4}-(0[1-9]|1[0-2])$'), -- YYYY-MM
    expected_kobo    BIGINT NOT NULL CHECK (expected_kobo >= 0), -- 0 = data gap (SCHEDULE_LINKED, no payroll data)
    executed_kobo    BIGINT NOT NULL DEFAULT 0 CHECK (executed_kobo >= 0),
    status           TEXT NOT NULL DEFAULT 'EXPECTED'
                     CHECK (status IN ('EXPECTED', 'EXECUTED', 'PARTIAL', 'SHORTFALL', 'WAIVED')),
    executed_at      TIMESTAMPTZ,               -- NULL until execution/waiver
    ledger_ref       TEXT,                      -- idempotent posting ref ispo:{employer}|{period}|{instrument}
    shortfall_reason TEXT,                      -- data_gap / zero remittance / late / waiver reason; NULL otherwise
    waived_by        TEXT,                      -- staff waver (dual control: != instrument.registered_by)
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, instrument_id, period)
);

-- Compliance report scans an employer's deductions across periods (joined
-- to ispo_instrument on (tenant, instrument_id)); this index covers the
-- per-instrument period-range read.
CREATE INDEX IF NOT EXISTS ispo_deduction_period_idx
    ON ispo_deduction (tenant_id, instrument_id, period);

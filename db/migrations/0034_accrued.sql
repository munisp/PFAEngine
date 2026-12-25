-- 0034_accrued.sql — Wave 15 Track B: accrued-rights actuarial valuation
-- (internal/accrued).
--
-- Context: employees who worked under the Defined Benefits scheme before
-- CPS adoption carry ACCRUED PENSION RIGHTS the employer must fund —
-- federally via a COBRA-issued bond, for states via the RBBRFA (the fund
-- side is Wave 15 Track A, internal/rbbrfa / 0033, whose funded-ratio
-- liability source consumes this track's Outstanding seam over SUBMITTED
-- runs). Computing the liability needs a documented, parametric
-- present-value model per member; these tables persist the valuation
-- runs and their per-member results so every computed kobo is exactly
-- reproducible from the stored assumptions for bond documentation.
--
-- THE MODEL IS AN ASSUMED-MODEL: params are inputs supplied per run,
-- every API response is flagged actuarial_review_required=true, and a
-- qualified actuary must sign the assumptions off. The dual-control
-- lifecycle COMPUTED -> REVIEWED -> SUBMITTED is engine-enforced
-- (reviewer != computer); only SUBMITTED is terminal and bond-facing.
--
--   accrued_valuation_run  one valuation batch per employer: the
--                          actuarial params (jsonb), the member count and
--                          total accrued liability (integer kobo, DA-03),
--                          and the dual-control lifecycle stamps.
--
--   accrued_right          one row per (run, member_ref): the member's
--                          inputs (dob, hire/transition dates, terminal
--                          annual salary), the derived service years
--                          (×1000), the computed accrued right (kobo),
--                          the cumulative redeemed kobo (redemption hook
--                          nets Outstanding down), and the integer
--                          factors jsonb (per-mille, ×1000 — documented
--                          in internal/accrued/factors.go).
--
-- Not WORM: mutable operational valuation state (like annuity_quote in
-- 0031); redemptions and lifecycle transitions deliberately update rows.
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS accrued_valuation_run (
    tenant_id           TEXT NOT NULL,
    id                  TEXT NOT NULL,           -- avr-<n>, engine-assigned
    employer_id         TEXT NOT NULL,
    -- Actuarial assumptions (see internal/accrued.Params):
    --   accrual_rate_mille, salary_escalation_bps, discount_bps,
    --   retirement_age, life_expectancy_years.
    params              JSONB NOT NULL,
    status              TEXT NOT NULL DEFAULT 'COMPUTED'
                        CHECK (status IN ('COMPUTED','REVIEWED','SUBMITTED')),
    members             INT NOT NULL CHECK (members > 0),
    total_accrued_kobo  BIGINT NOT NULL CHECK (total_accrued_kobo >= 0),
    computed_by         TEXT NOT NULL,
    computed_at         TIMESTAMPTZ NOT NULL,
    reviewed_by         TEXT,                    -- dual control: != computed_by (engine-enforced)
    reviewed_at         TIMESTAMPTZ,
    submitted_at        TIMESTAMPTZ,             -- terminal stamp; only SUBMITTED feeds Outstanding
    notes               TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- The RBBRFA liability seam: an employer's SUBMITTED runs.
CREATE INDEX IF NOT EXISTS accrued_valuation_run_employer_idx
    ON accrued_valuation_run (tenant_id, employer_id, status);

CREATE TABLE IF NOT EXISTS accrued_right (
    tenant_id                    TEXT NOT NULL,
    run_id                       TEXT NOT NULL,
    member_ref                   TEXT NOT NULL,  -- batch-scoped member reference (legacy ingestion feed)
    dob                          DATE NOT NULL,
    hire_date                    DATE NOT NULL,
    transition_date              DATE NOT NULL,
    terminal_annual_salary_kobo  BIGINT NOT NULL CHECK (terminal_annual_salary_kobo > 0),
    service_years_mille          INT NOT NULL CHECK (service_years_mille >= 0),  -- years ×1000
    annual_pension_kobo          BIGINT NOT NULL CHECK (annual_pension_kobo >= 0),  -- B before factors
    accrued_kobo                 BIGINT NOT NULL CHECK (accrued_kobo >= 0),
    redeemed_kobo                BIGINT NOT NULL DEFAULT 0 CHECK (redeemed_kobo >= 0),
    -- Integer factors per-mille (×1000), computed at ×1e6 precision
    -- (internal/accrued/factors.go):
    --   annuity_factor_mille, escalation_factor_mille, discount_factor_mille.
    factors                      JSONB NOT NULL,
    created_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, run_id, member_ref),
    FOREIGN KEY (tenant_id, run_id)
        REFERENCES accrued_valuation_run (tenant_id, id),
    -- A redemption can never exceed the member's accrued right
    -- (engine-enforced; the CHECK is the last line of defence).
    CONSTRAINT accrued_right_redeem_bound CHECK (redeemed_kobo <= accrued_kobo)
);

-- Boot rehydration + per-run member scans.
CREATE INDEX IF NOT EXISTS accrued_right_run_idx
    ON accrued_right (tenant_id, run_id);

COMMENT ON TABLE accrued_valuation_run IS
    'Wave 15 Track B: accrued-rights actuarial valuation run (ASSUMED-MODEL, actuarial_review_required). Dual-control lifecycle COMPUTED->REVIEWED->SUBMITTED (reviewer != computer); only SUBMITTED feeds the RBBRFA Outstanding liability seam. Money is integer kobo.';
COMMENT ON TABLE accrued_right IS
    'Wave 15 Track B: per-member accrued right within a valuation run — inputs, derived service years (×1000), computed accrued kobo, cumulative redeemed kobo (never exceeds accrued), and integer per-mille factors.';

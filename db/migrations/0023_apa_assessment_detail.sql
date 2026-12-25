-- 0023_apa_assessment_detail.sql — durable APA KPI assessment detail
-- (Wave 11, NFR-10 follow-up).
--
-- 0021 persisted only the assessed result columns of agent_kpi_assessment
-- (band, rates, multiplier, bonus pct, enrolments, assessed_at); the
-- volatile observation detail — eligible base, contributors, mobilised
-- kobo, management-fee kobo and bonus kobo — reloaded as zero after a
-- restart, and the gate flags re-derived from the stored withdrawal rate.
-- This migration widens the row so a restored assessment is complete:
--
--   - eligible_base / contributors — the KPI observation counters behind
--     the persisted retention/withdrawal rates.
--   - mobilised_kobo — the contributions the agent mobilised in the
--     period (the base the bonus was computed on).
--   - management_fees_kobo — the management-based fee accrual input to
--     the bonus.
--   - bonus_kobo — the accrued bonus amount. The WORM agent_commission
--     ledger remains the money truth; this column is observation detail,
--     never a payment record.
--   - bonus_gated / hard_gated — the withdrawal-gate outcomes, stored as
--     NULL-able booleans. Rows written before this migration carry NULL
--     here; readers fall back to re-deriving the flags from the stored
--     withdrawal_rate_mille (the pre-0023 behaviour), so legacy rows stay
--     valid and unchanged in meaning.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS. Money is integer kobo (DA-03).

ALTER TABLE agent_kpi_assessment
    ADD COLUMN IF NOT EXISTS eligible_base INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS contributors INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS mobilised_kobo BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS management_fees_kobo BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS bonus_kobo BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS bonus_gated BOOLEAN, -- NULL = pre-0023 row: re-derive from withdrawal_rate_mille
    ADD COLUMN IF NOT EXISTS hard_gated BOOLEAN;  -- NULL = pre-0023 row: re-derive from withdrawal_rate_mille

COMMENT ON COLUMN agent_kpi_assessment.bonus_kobo IS
    'Accrued APA bonus (observation detail; the WORM agent_commission ledger stays the money truth).';
COMMENT ON COLUMN agent_kpi_assessment.bonus_gated IS
    'Withdrawal bonus-gate outcome; NULL on pre-0023 rows means re-derive from withdrawal_rate_mille.';
COMMENT ON COLUMN agent_kpi_assessment.hard_gated IS
    'Withdrawal hard-gate outcome; NULL on pre-0023 rows means re-derive from withdrawal_rate_mille.';

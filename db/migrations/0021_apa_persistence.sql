-- 0021_apa_persistence.sql — durable APA (Accredited Pension Agent) KPI
-- state (Wave 10, NFR-10).
--
-- The PenCom APA fee circular (Sep 2025) KPI engine (internal/agents,
-- kpi.go) kept its activity log and assessments in memory only; a restart
-- lost them and with them the basis for the KPI-conditioned fee multiplier
-- and the annuitized performance bonus. This migration adds:
--
--   1. agent_activity — the append-only KPI activity log (contributions,
--      contingency withdrawals and ENROLMENT attribution links on
--      agent-mobilised members). member_id is NULL-able so rows minted
--      before a member link exists still persist. ref carries the
--      caller-supplied idempotency key; a partial unique index enforces
--      idempotent-by-ref writes (POST /api/v1/agents/{id}/activity).
--      Deliberately NOT a WORM table: the log is operational state like
--      rsa_employment (0020) — corrections are new rows, but the table is
--      not money (the money truth stays in the WORM agent_commission
--      ledger), so no WORM trigger is created here.
--   2. agent_kpi_assessment — one row per (tenant, agent, period): the
--      band, the KPI rates (per-mille of the unit: 70% = 700, 1.25x =
--      1250), the fee multiplier and the APA bonus pct. UNIQUE
--      (tenant_id, agent_id, period) mirrors the engine's one-assessment-
--      per-(agent, period) rule so a period's bonus can never persist
--      twice.
--   3. agent_commission.kind — classifies WORM commission entries
--      ('' = legacy FLAT_ORIGINATION, 'APA_PERFORMANCE_BONUS' = the G7
--      KPI bonus). The table's WORM trigger is untouched: ALTER TABLE
--      only widens the row.
--
-- Idempotent: CREATE TABLE IF NOT EXISTS / ADD COLUMN IF NOT EXISTS.
-- Rates are integer per-mille (never floats, DA-03); money is kobo.

CREATE TABLE IF NOT EXISTS agent_activity (
    id            TEXT NOT NULL,
    tenant_id     TEXT NOT NULL,
    agent_id      TEXT NOT NULL,
    member_id     TEXT,                     -- mobilised member/RSA; NULL until linked
    activity_kind TEXT NOT NULL,            -- CONTRIBUTION | CONTINGENCY_WITHDRAWAL | ENROLMENT
    amount_kobo   BIGINT NOT NULL DEFAULT 0 CHECK (amount_kobo >= 0),
    occurred_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    ref           TEXT NOT NULL DEFAULT '', -- caller idempotency key ('' = none)
    PRIMARY KEY (tenant_id, id)
);

-- Boot rehydration and KPI measurement scan per (tenant, agent).
CREATE INDEX IF NOT EXISTS agent_activity_tenant_agent_idx
    ON agent_activity (tenant_id, agent_id);

-- Idempotency: one row per caller ref (refs are optional; '' rows exempt).
CREATE UNIQUE INDEX IF NOT EXISTS agent_activity_ref_uniq
    ON agent_activity (tenant_id, agent_id, ref) WHERE ref <> '';

COMMENT ON TABLE agent_activity IS
    'APA KPI activity log (0021). Not WORM: operational state, corrections are new rows; idempotent by ref.';

CREATE TABLE IF NOT EXISTS agent_kpi_assessment (
    id                          TEXT NOT NULL,
    tenant_id                   TEXT NOT NULL,
    agent_id                    TEXT NOT NULL,
    period                      TEXT NOT NULL,          -- measurement period, e.g. '2026-11' or '2026-Q4'
    band                        TEXT NOT NULL,          -- A | B | C
    enrolments                  INT NOT NULL DEFAULT 0,
    retention_mille             INT NOT NULL DEFAULT 0, -- regular-contribution rate, per-mille (700 = 70%)
    withdrawal_rate_mille       INT NOT NULL DEFAULT 0, -- contingency-withdrawal rate, per-mille
    commission_multiplier_mille INT NOT NULL DEFAULT 0, -- fee multiplier after gate (1250/1000/500)
    apa_bonus_pct               INT NOT NULL DEFAULT 0, -- performance-bonus pct of mgmt fees (<= 40)
    assessed_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, agent_id, period)
);

COMMENT ON TABLE agent_kpi_assessment IS
    'APA KPI assessment per (tenant, agent, period) (0021). Rates are per-mille of the unit; one row per period.';

-- Commission kind on the existing WORM ledger ('' = legacy flat
-- origination; 'APA_PERFORMANCE_BONUS' = KPI bonus). ADD COLUMN only.
ALTER TABLE agent_commission ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT '';

-- 0041_micropension.sql — Wave 20 Track A (NFR-10): durable PPP account
-- registry (internal/micropension).
--
-- The PPP (Personal Pension Plan, successor to the retired Micro Pension
-- Plan) accounts were in-memory only: member-svc held them in a plain
-- map, so a restart evaporated balances, the Sep-2025 seasoning clocks
-- (opened_at anchors contingent access 3 months after ACCOUNT OPENING),
-- the per-account contingent-split override, the formal-remittance
-- conversion clock and the one-way CPS-conversion flag. The 24-hour
-- payout SLA register was already durable (micropension_withdrawal,
-- 0027) but the accounts themselves were not — a restart lost the money
-- view until member activity re-materialised it. This migration adds the
-- micropension_account registry keyed (tenant_id, person_id) so
-- member-svc writes through on every account mutation and rehydrates
-- DB-wins per person at boot.
--
-- The row mirrors the micropension.Account domain fields one-for-one
-- (ledger = the contribution journal mirror as JSONB) EXCEPT the
-- contingent-withdrawal register, which stays authoritative in
-- micropension_withdrawal (0027) and restores separately.
--
-- Deliberately NOT a WORM table: this is mutable operational state
-- (balances move on every contribution/withdrawal, conversion is a
-- one-way flag), like instant_topup in 0022 — the money truth stays in
-- the WORM ledger. The CPS conversion is nonetheless terminal at the DB
-- level: the repo's guarded upsert only advances a row while
-- converted_to_cps IS FALSE, so a stale write-through racing the
-- conversion can never resurrect a converted account's balances.
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS micropension_account (
    tenant_id                    TEXT NOT NULL,
    person_id                    TEXT NOT NULL REFERENCES person(id),
    owner_id                     TEXT NOT NULL DEFAULT '',  -- withdrawal-ID minting prefix ('' = legacy account-local IDs)
    contingent_kobo              BIGINT NOT NULL DEFAULT 0 CHECK (contingent_kobo >= 0),
    retirement_kobo              BIGINT NOT NULL DEFAULT 0 CHECK (retirement_kobo >= 0),
    opened_at                    TIMESTAMPTZ,               -- Sep-2025 seasoning anchor; NULL on legacy accounts
    first_contribution_at        TIMESTAMPTZ,
    last_contingent_withdrawal_at TIMESTAMPTZ,              -- 7-day cadence clock (monotonic via GREATEST on upsert)
    contingent_split_pct         INT CHECK (contingent_split_pct BETWEEN 0 AND 100), -- NULL = platform default (gazette conflict unresolved)
    formal_remittance_since      TIMESTAMPTZ,               -- earliest formal-sector remittance observed (monotonic via LEAST on upsert)
    converted_to_cps             BOOLEAN NOT NULL DEFAULT FALSE, -- one-way flag; terminal
    converted_at                 TIMESTAMPTZ,
    ledger                       JSONB NOT NULL DEFAULT '[]'::jsonb, -- contribution journal mirror (money truth stays in the WORM ledger)
    created_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, person_id),
    CHECK (converted_at IS NULL OR converted_to_cps)
);

-- Boot rehydration scans per tenant.
CREATE INDEX IF NOT EXISTS micropension_account_tenant_idx
    ON micropension_account (tenant_id, updated_at, person_id);

-- CPS-conversion sweep support: unconverted accounts with an observed
-- formal remittance are the conversion candidates.
CREATE INDEX IF NOT EXISTS micropension_account_conversion_due_idx
    ON micropension_account (tenant_id, formal_remittance_since)
    WHERE NOT converted_to_cps AND formal_remittance_since IS NOT NULL;

COMMENT ON TABLE micropension_account IS
    'PPP account registry (0041). Not WORM: mutable operational state; money truth stays in the WORM ledger. converted_to_cps is terminal — the guarded upsert never updates a converted row.';

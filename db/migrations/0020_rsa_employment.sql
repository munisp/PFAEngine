-- 0020_rsa_employment.sql — durable RSA employment history (Wave 7, NFR-10).
--
-- Wave 6 made the member registry durable (person / rsa_account / nominee);
-- the one volatile piece left was the RSA's employment history
-- (internal/member RSA.Employment), used by transfer and employer-change
-- flows. This migration adds the canonical table so member.Registry can
-- write through every employment mutation (store.MemberRepo.SaveEmployment)
-- and rehydrate the history on boot (LoadEmployments -> Registry.Restore).
-- DDL per docs/DR.md.
--
-- Deliberately NOT a WORM table: unlike the five append-only tables from
-- 0013_worm_ledger.sql, an employment row is expected to change after
-- insert — to_date is NULL while the employment is current and is set
-- (UPDATE) when the member changes employer. A BEFORE UPDATE trigger would
-- reject exactly that legitimate end-dating, so no WORM trigger is created
-- here and pfaengine_app retains UPDATE on this table via the 0013 default
-- privileges. Corrections are upserts keyed on the registry-assigned id.
--
-- Idempotent: CREATE TABLE IF NOT EXISTS + CREATE INDEX IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS rsa_employment (
    id          TEXT PRIMARY KEY,            -- registry-assigned (emp-N)
    tenant_id   TEXT NOT NULL,
    rsa_id      TEXT NOT NULL REFERENCES rsa_account(id),
    employer_id TEXT NOT NULL,
    from_date   DATE NOT NULL,
    to_date     DATE                         -- NULL while current (open-ended)
);

-- Boot rehydration loads a whole tenant's history grouped per RSA.
CREATE INDEX IF NOT EXISTS rsa_employment_tenant_rsa_idx
    ON rsa_employment (tenant_id, rsa_id);

COMMENT ON TABLE rsa_employment IS
    'RSA employment history (0020). Not WORM: to_date is updated when a member changes employer.';
COMMENT ON COLUMN rsa_employment.to_date IS
    'End date of the employment; NULL while it is the member''s current employment.';

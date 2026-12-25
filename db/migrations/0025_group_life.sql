-- 0025_group_life.sql — PRA 2014 s.4(5) group life insurance policy register
-- (Wave 12 Track B, NFR-10 durability).
--
-- PRA 2014 s.4(5) obliges every employer to maintain a Group Life
-- Insurance Policy (GLIP) for each employee with cover of at least 3x the
-- employee's annual total emolument, premium paid at commencement. Evidence
-- of the GLIP is also a hard input to the PenCom Pension Clearance
-- Certificate (PCC) eligibility check. The platform had no durable register
-- of these policies: the FR-515 GLIP artefact (internal/employer) is an
-- in-memory onboarding-step validation only, so an employer could not prove
-- continuous group-life cover across renewals and the PCC check had no
-- policy source.
--
-- This migration adds group_life_policy, the durable register behind
-- internal/grouplife (engine) + internal/store.GroupLifeRepo (write-
-- through, DB-wins Restore per tenant). Full history is retained: a
-- replacement policy SUPERSEDES the prior ACTIVE row (one ACTIVE policy per
-- employer enforced in the engine, NOT by unique index, so the supersession
-- chain stays auditable), and the daily expiry sweep (member-svc job
-- group-life-sweep, cron SCHED_GROUP_LIFE_SWEEP 05:29) flips ACTIVE rows
-- past expires_on to EXPIRED.
--
-- Money is integer kobo (DA-03). premium_kobo must be positive: the
-- statute requires the premium paid at commencement, so a zero-premium
-- policy is never registered (engine enforces too).
--
-- Deliberately NOT a WORM table: this is operational compliance state (like
-- instant_topup in 0022), mutated by supersede/verify/expire transitions.
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS group_life_policy (
    tenant_id         TEXT NOT NULL,
    id                TEXT NOT NULL,
    employer_id       TEXT NOT NULL,
    insurer_name      TEXT NOT NULL,
    insurer_licence   TEXT,                        -- NAICOM licence number (free text)
    policy_number     TEXT NOT NULL,
    coverage_kobo     BIGINT NOT NULL CHECK (coverage_kobo >= 0),
    premium_kobo      BIGINT NOT NULL CHECK (premium_kobo > 0), -- premium paid at commencement (PRA s.4(5))
    employees_covered INT NOT NULL DEFAULT 0 CHECK (employees_covered >= 0),
    starts_on         DATE NOT NULL,
    expires_on        DATE NOT NULL,
    status            TEXT NOT NULL DEFAULT 'ACTIVE'
                      CHECK (status IN ('ACTIVE', 'EXPIRED', 'SUPERSEDED', 'CANCELLED')),
    superseded_by     TEXT,                        -- replacement policy id; NULL while ACTIVE/EXPIRED/CANCELLED
    verified_by       TEXT,                        -- staff verifier of the certificate document
    verified_at       TIMESTAMPTZ,                 -- NULL until staff verification
    evidence_ref      TEXT,                        -- blobstore document id of the certificate; NULL when not uploaded
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    CHECK (expires_on > starts_on)
);

-- Current-policy + history reads per employer (the register route and the
-- PCC PolicyChecker seam both filter (tenant, employer, status)).
CREATE INDEX IF NOT EXISTS group_life_policy_employer_idx
    ON group_life_policy (tenant_id, employer_id, status);

-- Daily expiry sweep + renewal-due window scans per tenant.
CREATE INDEX IF NOT EXISTS group_life_policy_sweep_idx
    ON group_life_policy (tenant_id, status, expires_on);

COMMENT ON TABLE group_life_policy IS
    'PRA 2014 s.4(5) group life insurance register (0025). One ACTIVE policy per employer enforced in engine (supersede keeps history); cover >= 3x annual total emolument checked by internal/grouplife CoverageCheck; kobo (DA-03). Not WORM: supersede/verify/expire transitions mutate rows.';

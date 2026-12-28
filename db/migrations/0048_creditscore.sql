-- 0048_creditscore.sql — PENSION-SCORE CREDIT PASSPORT (Wave 33 Track 5,
-- docs/PENSION-SCORE.md): consent-based 300-900 score derived from RSA
-- contribution history, exposed to B2B partners under NDPA 2023 consent.
--
-- This migration adds:
--
--   credit_consent — the NDPA consent register. A member grants one
--   named partner access with a scope (score_only | score_plus_history)
--   and an expiry (<= 365 days, enforced by CHECK), revocable at any
--   time. Expiry is DERIVED from expires_at (expired == absent, fail
--   closed) — never a status. NOT a WORM table: consent is a living
--   legal state, but the only permitted mutation is the one-way
--   transition GRANTED -> REVOKED (+ revoked_at), enforced by the
--   credit_consent_update_guard trigger; every other UPDATE and every
--   DELETE is rejected. The full change history is in the WORM audit
--   chain (creditscore.consent_granted / consent_revoked events).
--
--   credit_score_snapshot — WORM score snapshots: computed on demand
--   from the ledger projection, persisted with inputs_hash (sha256 of
--   the canonical contribution event list) so partners get consistent
--   values within the 24h freshness window; recomputation appends a NEW
--   row, history is never edited. features jsonb holds the integer
--   feature vector (months_active, streak_max, gap_count, recency_days,
--   amount_cv_bp, balance_growth_slope_bp, coverage_bp) for
--   explainability audit.
--
--   credit_score_pull — WORM partner-pull audit: every authorised
--   partner score read leaves one row (partner, scope served, consent
--   id). NDPA accountability: who saw whose score, when, under which
--   consent.
--
-- Conventions: tenant-scoped composite PKs, idempotent (IF NOT EXISTS /
-- CREATE OR REPLACE / DROP IF EXISTS), WORM via the platform
-- reject_innovation_mutation() blocker + REVOKE from pfaengine_app
-- (guarded, same posture as 0013/0043). Money-adjacent audit truth:
-- triggers make the three tables tamper-evident at the DB layer.

CREATE TABLE IF NOT EXISTS credit_consent (
    tenant_id  TEXT NOT NULL,
    id         TEXT NOT NULL,                -- engine-minted cc-NNNNNN (per tenant)
    rsa_id     TEXT NOT NULL,                -- member-rsa:{rsa_id} is the ledger account
    partner    TEXT NOT NULL,                -- B2B partner id (key issuance is an ops process)
    scope      TEXT NOT NULL
               CHECK (scope IN ('score_only', 'score_plus_history')),
    status     TEXT NOT NULL DEFAULT 'GRANTED'
               CHECK (status IN ('GRANTED', 'REVOKED')),
    granted_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,         -- NDPA: consent is time-boxed (<= 365 days)
    revoked_at TIMESTAMPTZ,                  -- NULL while GRANTED
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    CHECK (expires_at > granted_at),
    CHECK (expires_at <= granted_at + INTERVAL '366 days'), -- 365d ceiling + leap slack
    CHECK ((status = 'GRANTED' AND revoked_at IS NULL) OR
           (status = 'REVOKED' AND revoked_at IS NOT NULL))
);

-- Partner pull consent lookup: active consent for (rsa, partner).
CREATE INDEX IF NOT EXISTS idx_credit_consent_rsa_partner
    ON credit_consent (tenant_id, rsa_id, partner, status);

COMMENT ON TABLE credit_consent IS
    'NDPA consent register for the pension-score credit passport (0048). One-way lifecycle GRANTED -> REVOKED enforced by credit_consent_update_guard; expiry derived from expires_at (expired == absent, fail closed). Full change history lives in the WORM audit chain.';

CREATE TABLE IF NOT EXISTS credit_score_snapshot (
    tenant_id   TEXT NOT NULL,
    id          TEXT NOT NULL,               -- engine-minted css-<unixnano>-<seq>
    rsa_id      TEXT NOT NULL,
    score       INT  NOT NULL CHECK (score BETWEEN 300 AND 900),
    band        TEXT NOT NULL
                CHECK (band IN ('POOR', 'FAIR', 'GOOD', 'VERY_GOOD', 'EXCELLENT')),
    features    JSONB NOT NULL,              -- integer feature vector (explainability audit)
    inputs_hash TEXT NOT NULL,               -- sha256 of canonical contribution events
    computed_at TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- Freshness lookup: newest snapshot per RSA.
CREATE INDEX IF NOT EXISTS idx_credit_score_snapshot_rsa
    ON credit_score_snapshot (tenant_id, rsa_id, computed_at DESC);

COMMENT ON TABLE credit_score_snapshot IS
    'WORM pension-score snapshots (0048). Served within the 24h freshness window while inputs_hash matches the ledger projection; recomputation appends a new row, never edits. features jsonb = the explainability vector.';

CREATE TABLE IF NOT EXISTS credit_score_pull (
    tenant_id  TEXT NOT NULL,
    id         TEXT NOT NULL,                -- engine-minted csp-<unixnano>-<seq>
    rsa_id     TEXT NOT NULL,
    partner    TEXT NOT NULL,
    scope      TEXT NOT NULL
               CHECK (scope IN ('score_only', 'score_plus_history')),
    consent_id TEXT NOT NULL,                -- the consent that authorised this pull
    pulled_at  TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- NDPA accountability report: who pulled whose score, when.
CREATE INDEX IF NOT EXISTS idx_credit_score_pull_rsa
    ON credit_score_pull (tenant_id, rsa_id, pulled_at DESC);
CREATE INDEX IF NOT EXISTS idx_credit_score_pull_partner
    ON credit_score_pull (tenant_id, partner, pulled_at DESC);

COMMENT ON TABLE credit_score_pull IS
    'WORM audit of authorised partner score pulls (0048): partner, scope served, consent id. Denied pulls are recorded in the WORM audit chain (creditscore.pull_denied), not here.';

-- --- consent mutation guard ---------------------------------------------------
-- Only the one-way transition GRANTED -> REVOKED (setting revoked_at) is
-- permitted; every other UPDATE and every DELETE is rejected. This keeps
-- the register tamper-evident while allowing the revoke the NDPA
-- guarantees.
CREATE OR REPLACE FUNCTION credit_consent_update_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.status = 'REVOKED' THEN
        RAISE EXCEPTION 'credit_consent % is terminal (REVOKED)', OLD.id;
    END IF;
    IF NEW.status <> 'REVOKED'
       OR NEW.revoked_at IS NULL
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.id IS DISTINCT FROM OLD.id
       OR NEW.rsa_id IS DISTINCT FROM OLD.rsa_id
       OR NEW.partner IS DISTINCT FROM OLD.partner
       OR NEW.scope IS DISTINCT FROM OLD.scope
       OR NEW.granted_at IS DISTINCT FROM OLD.granted_at
       OR NEW.expires_at IS DISTINCT FROM OLD.expires_at THEN
        RAISE EXCEPTION 'credit_consent allows only GRANTED -> REVOKED (revoked_at); row is otherwise immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS credit_consent_guard ON credit_consent;
CREATE TRIGGER credit_consent_guard
    BEFORE UPDATE ON credit_consent
    FOR EACH ROW EXECUTE FUNCTION credit_consent_update_guard();

-- --- WORM enforcement on snapshots + pull audit --------------------------------
-- Reuses the platform append-only blocker; CREATE OR REPLACE keeps this
-- file self-contained if applied standalone (same as 0013/0043).
CREATE OR REPLACE FUNCTION reject_innovation_mutation() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only (WORM)', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS credit_score_snapshot_worm ON credit_score_snapshot;
CREATE TRIGGER credit_score_snapshot_worm
    BEFORE UPDATE OR DELETE ON credit_score_snapshot
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

DROP TRIGGER IF EXISTS credit_score_pull_worm ON credit_score_pull;
CREATE TRIGGER credit_score_pull_worm
    BEFORE UPDATE OR DELETE ON credit_score_pull
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

DROP TRIGGER IF EXISTS credit_consent_nodelete ON credit_consent;
CREATE TRIGGER credit_consent_nodelete
    BEFORE DELETE ON credit_consent
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- Match the 0013 role posture: the app role may append/insert and may
-- revoke consents (UPDATE status only — the trigger narrows it further)
-- but may never edit or delete snapshots/pulls. Guarded so the migration
-- also applies where the role has not been bootstrapped.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_app') THEN
        EXECUTE 'REVOKE UPDATE, DELETE ON credit_score_snapshot FROM pfaengine_app';
        EXECUTE 'REVOKE UPDATE, DELETE ON credit_score_pull FROM pfaengine_app';
        EXECUTE 'REVOKE DELETE ON credit_consent FROM pfaengine_app';
    END IF;
END
$$;

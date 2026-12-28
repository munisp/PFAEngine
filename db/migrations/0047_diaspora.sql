-- 0047_diaspora.sql — diaspora remittance-to-pension rail (Wave 33 Track 4).
--
-- Diaspora sponsors abroad (UK/US/EU) fund the RSAs of family members in
-- Nigeria in FCY (USD/GBP/EUR); the platform books FX and credits the RSA
-- in NGN kobo. Four tables:
--
--   diaspora_sponsor    — the abroad sponsor register. Registration is an
--                         ops intake (PENDING_VERIFICATION); staff activate
--                         after external KYC/AML clears, or suspend. Only
--                         status/updated_at may ever change — the identity
--                         payload is frozen by trigger (a rewritten sponsor
--                         identity is a broken AML trail).
--   diaspora_link       — sponsor -> beneficiary RSA consent edge. The
--                         beneficiary (a member) must GRANT consent before
--                         any remittance can be created; REVOKE stops all
--                         future remittances but never rewrites history.
--                         Unique per (sponsor, rsa) pair; only the consent
--                         columns are mutable.
--   diaspora_remittance — WORM money truth. One row per remittance with the
--                         FX quote locked at creation (rate micros, NGN
--                         kobo) and the deterministic ledger reference
--                         (idempotent replay anchor). Status transitions
--                         INITIATED -> SETTLED | FAILED, SETTLED ->
--                         REFUNDED; money columns are frozen by trigger,
--                         DELETE is blocked outright — a correction is a
--                         reversal (REFUNDED), never an edit.
--   diaspora_schedule   — recurring standing remittances (WEEKLY/MONTHLY).
--                         The funding terms (sponsor/beneficiary/currency/
--                         amount/cadence) are frozen once created — a change
--                         of terms is a new schedule; only active/next_run/
--                         last_run_date/updated_at move.
--
-- Money is integer minor units throughout (DA-03): amount_cents in FCY
-- cents/pence, ngn_kobo in kobo, fx_rate_micros = NGN per 1.00 FCY unit
-- scaled by 1e6 (1 USD = 1500.000000 NGN -> 1500000000).
--
-- Grants: pfaengine_app inherits SELECT/INSERT/UPDATE via the ALTER
-- DEFAULT PRIVILEGES established in 0013; the triggers (not REVOKE) are
-- the enforcement because the engine legitimately updates status/consent/
-- schedule bookkeeping columns.
--
-- Idempotent: CREATE TABLE IF NOT EXISTS, CREATE INDEX IF NOT EXISTS,
-- CREATE OR REPLACE FUNCTION, DROP TRIGGER IF EXISTS + CREATE TRIGGER.

CREATE TABLE IF NOT EXISTS diaspora_sponsor (
    tenant_id  TEXT        NOT NULL,
    id         TEXT        NOT NULL,
    full_name  TEXT        NOT NULL,
    country    TEXT        NOT NULL, -- ISO 3166-1 alpha-2 (residence)
    email      TEXT        NOT NULL,
    id_doc_ref TEXT        NOT NULL DEFAULT '', -- external KYC document reference
    status     TEXT        NOT NULL DEFAULT 'PENDING_VERIFICATION'
               CHECK (status IN ('PENDING_VERIFICATION', 'ACTIVE', 'SUSPENDED')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

CREATE TABLE IF NOT EXISTS diaspora_link (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    sponsor_id       TEXT        NOT NULL,
    beneficiary_rsa  TEXT        NOT NULL,
    consent_status   TEXT        NOT NULL DEFAULT 'PENDING'
                     CHECK (consent_status IN ('PENDING', 'GRANTED', 'REVOKED')),
    consent_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, sponsor_id, beneficiary_rsa),
    FOREIGN KEY (tenant_id, sponsor_id)
        REFERENCES diaspora_sponsor (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS diaspora_link_rsa_idx
    ON diaspora_link (tenant_id, beneficiary_rsa);

CREATE TABLE IF NOT EXISTS diaspora_remittance (
    tenant_id       TEXT        NOT NULL,
    id              TEXT        NOT NULL,
    sponsor_id      TEXT        NOT NULL,
    beneficiary_rsa TEXT        NOT NULL,
    link_id         TEXT        NOT NULL,
    currency        TEXT        NOT NULL CHECK (currency IN ('USD', 'GBP', 'EUR')),
    amount_cents    BIGINT      NOT NULL CHECK (amount_cents > 0),
    fx_rate_micros  BIGINT      NOT NULL CHECK (fx_rate_micros > 0),
    ngn_kobo        BIGINT      NOT NULL CHECK (ngn_kobo > 0),
    ledger_ref      TEXT        NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'INITIATED'
                    CHECK (status IN ('INITIATED', 'SETTLED', 'FAILED', 'REFUNDED')),
    schedule_id     TEXT,                  -- NULL = ad-hoc remittance
    due_date        DATE,                  -- the schedule due date this row fulfils
    ledger_entry_id TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    settled_at      TIMESTAMPTZ,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, ledger_ref)
);

-- Idempotency anchors: one ledger posting per remittance (ledger_ref), one
-- remittance row per (schedule, due date) so RunDueSchedules re-runs never
-- duplicate.
CREATE UNIQUE INDEX IF NOT EXISTS diaspora_remittance_sched_due_uidx
    ON diaspora_remittance (tenant_id, schedule_id, due_date)
    WHERE schedule_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS diaspora_remittance_status_idx
    ON diaspora_remittance (tenant_id, status);

CREATE TABLE IF NOT EXISTS diaspora_schedule (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    sponsor_id       TEXT        NOT NULL,
    beneficiary_rsa  TEXT        NOT NULL,
    link_id          TEXT        NOT NULL,
    currency         TEXT        NOT NULL CHECK (currency IN ('USD', 'GBP', 'EUR')),
    amount_cents     BIGINT      NOT NULL CHECK (amount_cents > 0),
    cadence          TEXT        NOT NULL CHECK (cadence IN ('WEEKLY', 'MONTHLY')),
    active           BOOLEAN     NOT NULL DEFAULT true,
    next_run         DATE        NOT NULL,
    last_run_date    DATE,       -- last due date a remittance row was created for
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS diaspora_schedule_due_idx
    ON diaspora_schedule (tenant_id, next_run) WHERE active;

-- ---- immutability guards -------------------------------------------------

-- Sponsor: identity payload frozen; only status/updated_at may change
-- (PENDING_VERIFICATION -> ACTIVE | SUSPENDED staff ops transitions).
CREATE OR REPLACE FUNCTION diaspora_sponsor_guard() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id  IS DISTINCT FROM OLD.tenant_id
       OR NEW.id         IS DISTINCT FROM OLD.id
       OR NEW.full_name  IS DISTINCT FROM OLD.full_name
       OR NEW.country    IS DISTINCT FROM OLD.country
       OR NEW.email      IS DISTINCT FROM OLD.email
       OR NEW.id_doc_ref IS DISTINCT FROM OLD.id_doc_ref
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'diaspora_sponsor identity columns are immutable (id=%)', OLD.id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS diaspora_sponsor_guard_trg ON diaspora_sponsor;
CREATE TRIGGER diaspora_sponsor_guard_trg
    BEFORE UPDATE ON diaspora_sponsor
    FOR EACH ROW EXECUTE FUNCTION diaspora_sponsor_guard();

-- Link: the edge (sponsor, beneficiary) is frozen; only the consent
-- lifecycle columns move.
CREATE OR REPLACE FUNCTION diaspora_link_guard() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.sponsor_id      IS DISTINCT FROM OLD.sponsor_id
       OR NEW.beneficiary_rsa IS DISTINCT FROM OLD.beneficiary_rsa
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'diaspora_link edge columns are immutable (id=%)', OLD.id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS diaspora_link_guard_trg ON diaspora_link;
CREATE TRIGGER diaspora_link_guard_trg
    BEFORE UPDATE ON diaspora_link
    FOR EACH ROW EXECUTE FUNCTION diaspora_link_guard();

-- Remittance (WORM money truth): every money/identity column frozen; only
-- status, ledger_entry_id, settled_at, updated_at may change. DELETE is
-- blocked — a correction is a REFUNDED reversal row, never an edit.
CREATE OR REPLACE FUNCTION diaspora_remittance_guard() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.sponsor_id      IS DISTINCT FROM OLD.sponsor_id
       OR NEW.beneficiary_rsa IS DISTINCT FROM OLD.beneficiary_rsa
       OR NEW.link_id         IS DISTINCT FROM OLD.link_id
       OR NEW.currency        IS DISTINCT FROM OLD.currency
       OR NEW.amount_cents    IS DISTINCT FROM OLD.amount_cents
       OR NEW.fx_rate_micros  IS DISTINCT FROM OLD.fx_rate_micros
       OR NEW.ngn_kobo        IS DISTINCT FROM OLD.ngn_kobo
       OR NEW.ledger_ref      IS DISTINCT FROM OLD.ledger_ref
       OR NEW.schedule_id     IS DISTINCT FROM OLD.schedule_id
       OR NEW.due_date        IS DISTINCT FROM OLD.due_date
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'diaspora_remittance money columns are immutable (id=%)', OLD.id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS diaspora_remittance_guard_trg ON diaspora_remittance;
CREATE TRIGGER diaspora_remittance_guard_trg
    BEFORE UPDATE ON diaspora_remittance
    FOR EACH ROW EXECUTE FUNCTION diaspora_remittance_guard();

DROP TRIGGER IF EXISTS diaspora_remittance_worm ON diaspora_remittance;
CREATE TRIGGER diaspora_remittance_worm
    BEFORE DELETE ON diaspora_remittance
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- Schedule: funding terms frozen; only active/next_run/last_run_date/
-- updated_at move (pause/resume + the idempotent run watermark).
CREATE OR REPLACE FUNCTION diaspora_schedule_guard() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id       IS DISTINCT FROM OLD.tenant_id
       OR NEW.id              IS DISTINCT FROM OLD.id
       OR NEW.sponsor_id      IS DISTINCT FROM OLD.sponsor_id
       OR NEW.beneficiary_rsa IS DISTINCT FROM OLD.beneficiary_rsa
       OR NEW.link_id         IS DISTINCT FROM OLD.link_id
       OR NEW.currency        IS DISTINCT FROM OLD.currency
       OR NEW.amount_cents    IS DISTINCT FROM OLD.amount_cents
       OR NEW.cadence         IS DISTINCT FROM OLD.cadence
       OR NEW.created_at      IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'diaspora_schedule funding terms are immutable (id=%)', OLD.id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS diaspora_schedule_guard_trg ON diaspora_schedule;
CREATE TRIGGER diaspora_schedule_guard_trg
    BEFORE UPDATE ON diaspora_schedule
    FOR EACH ROW EXECUTE FUNCTION diaspora_schedule_guard();

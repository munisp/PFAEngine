-- 0028_dataprotection.sql — NDPA 2023 + GAID 2025 data-protection
-- compliance register and PenCom Revised ICT Guidelines / PPP Guidelines
-- VAPT evidence pack (Wave 13 Track C, NFR-10 durability).
--
-- PFAs are Data Controllers of Major Importance under the NDPA 2023, so
-- the platform must evidence: a DPO appointment record (s.32), a DPIA
-- register (s.28), the annual NDPC compliance audit return (GAID 2025,
-- due 31 March of the following year), a personal-data breach-notification
-- workflow (s.40: NDPC within 72 hours; high-risk breaches also notify
-- affected data subjects), and a processor-agreements register (s.29).
-- The Revised ICT Guidelines (with the PPP Guidelines) add the ANNUAL
-- independent external VAPT obligation with security-status reporting to
-- PenCom: engagements, findings counts, retest log and the PenCom
-- submission marker.
--
-- These tables back internal/dataprotection (engine) +
-- internal/store.DPRepo (write-through, DB-wins Restore per tenant).
-- Deliberately NOT WORM tables: this is operational compliance state
-- (breach workflow transitions, DPO supersession, VAPT submission
-- tracking mutate rows); the tamper-evident trail rides the WORM
-- audit_event chain via the engine audit hook. Idempotent:
-- CREATE TABLE / INDEX IF NOT EXISTS.

-- DPO appointment record (NDPA 2023 s.32). At most one ACTIVE DPO per
-- tenant (partial unique index below); history rows stay with
-- active = false.
CREATE TABLE IF NOT EXISTS dp_dpo (
    tenant_id    TEXT NOT NULL,
    id           TEXT NOT NULL,
    name         TEXT NOT NULL,
    email        TEXT NOT NULL,
    phone        TEXT,
    appointed_at TIMESTAMPTZ NOT NULL,
    active       BOOLEAN NOT NULL DEFAULT TRUE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- One ACTIVE DPO per tenant (engine enforces the supersession; the index
-- is the concurrency backstop).
CREATE UNIQUE INDEX IF NOT EXISTS dp_dpo_one_active_idx
    ON dp_dpo (tenant_id) WHERE active;

-- DPIA register (NDPA 2023 s.28 / GAID 2025). HIGH-risk entries cannot be
-- approved without recorded mitigations (engine enforces).
CREATE TABLE IF NOT EXISTS dp_dpia (
    tenant_id   TEXT NOT NULL,
    id          TEXT NOT NULL,
    title       TEXT NOT NULL,
    purpose     TEXT NOT NULL,               -- processing purpose
    risk        TEXT NOT NULL CHECK (risk IN ('LOW', 'MEDIUM', 'HIGH')),
    mitigations TEXT,
    status      TEXT NOT NULL DEFAULT 'DRAFT' CHECK (status IN ('DRAFT', 'APPROVED')),
    approved_by TEXT,
    approved_at TIMESTAMPTZ,                 -- NULL until staff approval
    review_due  DATE NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS dp_dpia_status_idx
    ON dp_dpia (tenant_id, status, review_due);

-- Data-processor agreements register (NDPA 2023 s.29).
CREATE TABLE IF NOT EXISTS dp_processor (
    tenant_id  TEXT NOT NULL,
    id         TEXT NOT NULL,
    vendor     TEXT NOT NULL,
    purpose    TEXT NOT NULL,
    signed_on  DATE NOT NULL,
    expires_on DATE NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    CHECK (expires_on > signed_on)
);

CREATE INDEX IF NOT EXISTS dp_processor_expiry_idx
    ON dp_processor (tenant_id, expires_on);

-- Annual NDPC compliance audit return (GAID 2025): one row per
-- (tenant, year), due 31 March of the following year; unsubmitted past
-- the deadline is a filing breach (derived, not stored).
CREATE TABLE IF NOT EXISTS dp_audit_return (
    tenant_id    TEXT NOT NULL,
    id           TEXT NOT NULL,              -- ar-<year>
    year         INT NOT NULL CHECK (year >= 2023),
    submitted    BOOLEAN NOT NULL DEFAULT FALSE,
    submitted_at TIMESTAMPTZ,                -- NULL until filed
    ref          TEXT,                       -- NDPC filing reference; NULL until filed
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, year)
);

-- Personal-data breach workflow (NDPA 2023 s.40): notification timestamps
-- are recorded by explicit staff actions; closure requires the NDPC
-- notification and, for HIGH/CRITICAL severity, the affected-subject
-- notification (engine enforces).
CREATE TABLE IF NOT EXISTS dp_breach (
    tenant_id            TEXT NOT NULL,
    id                   TEXT NOT NULL,
    detected_at          TIMESTAMPTZ NOT NULL,
    description          TEXT NOT NULL,
    affected_count       INT NOT NULL DEFAULT 0 CHECK (affected_count >= 0),
    severity             TEXT NOT NULL CHECK (severity IN ('LOW', 'MEDIUM', 'HIGH', 'CRITICAL')),
    status               TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'CONTAINED', 'CLOSED')),
    ndpc_notified_at     TIMESTAMPTZ,        -- NULL until staff records NDPA s.40 notification
    subjects_notified_at TIMESTAMPTZ,        -- NULL until staff records subject notification
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS dp_breach_status_idx
    ON dp_breach (tenant_id, status);

-- Independent external VAPT engagements (PenCom Revised ICT Guidelines +
-- PPP Guidelines): annual cadence, findings counts by severity, retest
-- log marker and PenCom security-status submission tracking.
CREATE TABLE IF NOT EXISTS dp_vapt (
    tenant_id          TEXT NOT NULL,
    id                 TEXT NOT NULL,
    vendor             TEXT NOT NULL,        -- independent external tester
    scope              TEXT NOT NULL,
    started_on         DATE NOT NULL,
    completed_on       DATE,                 -- NULL while the engagement runs
    findings_critical  INT NOT NULL DEFAULT 0 CHECK (findings_critical >= 0),
    findings_high      INT NOT NULL DEFAULT 0 CHECK (findings_high >= 0),
    findings_medium    INT NOT NULL DEFAULT 0 CHECK (findings_medium >= 0),
    findings_low       INT NOT NULL DEFAULT 0 CHECK (findings_low >= 0),
    report_ref         TEXT,
    retest_due         DATE,                 -- findings-retest log marker
    pencom_reported_at TIMESTAMPTZ,          -- NULL until the security-status report is filed with PenCom
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- Annual-cadence check scans the last completed engagement per tenant.
CREATE INDEX IF NOT EXISTS dp_vapt_completed_idx
    ON dp_vapt (tenant_id, completed_on);

COMMENT ON TABLE dp_dpo IS
    'NDPA 2023 s.32 DPO appointment register (0028). One ACTIVE record per tenant (dp_dpo_one_active_idx); supersession keeps history.';
COMMENT ON TABLE dp_dpia IS
    'NDPA 2023 s.28 DPIA register (0028). HIGH-risk approval requires recorded mitigations (engine-enforced).';
COMMENT ON TABLE dp_processor IS
    'NDPA 2023 s.29 data-processor agreements register (0028).';
COMMENT ON TABLE dp_audit_return IS
    'GAID 2025 annual NDPC compliance audit return (0028): due 31 March following year; unsubmitted past due = filing breach.';
COMMENT ON TABLE dp_breach IS
    'NDPA 2023 s.40 personal-data breach workflow (0028): NDPC 72h + subject-notification timestamps via staff actions.';
COMMENT ON TABLE dp_vapt IS
    'PenCom Revised ICT Guidelines annual independent external VAPT evidence (0028): findings, retest log, PenCom submission tracking.';

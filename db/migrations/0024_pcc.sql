-- 0024_pcc.sql — PenCom Pension Clearance Certificate (PCC) evidence-pack
-- applications (Wave 12 Track A, FR-520 follow-up / PenCom PCC regime).
--
-- A PCC attests that an employer has remitted ALL pension contributions
-- due (and, per PRA 2014 s.4(5), maintains group life insurance for its
-- employees); it is required for federal government contracts and is
-- valid ONE YEAR from issue. Until now the compliance states were tracked
-- (employer-portal PENDING|COMPLIANT|WATCH|DEFAULTING) but the
-- certificate evidence pack was a manual, off-platform exercise. This
-- table persists the PCC application lifecycle the PFA runs from its own
-- records (internal/pcc engine + cmd/employer-portal routes):
--
--   DRAFT -> EVIDENCE_READY -> SUBMITTED -> ISSUED | REJECTED
--                                   ISSUED -> EXPIRED (expires_at passed)
--
-- The evidence pack (evidence jsonb) is the payload the PFA produces
-- from its records: remittance summary (outstanding penalty charge count
-- + kobo), group-life verification outcome, period coverage and the
-- verification findings. It is recomputed by RefreshEvidence and frozen
-- once the application is SUBMITTED.
--
-- NOT WORM until ISSUED: DRAFT/EVIDENCE_READY/SUBMITTED rows are working
-- state. Immutability is enforced in the engine (no update path mutates
-- an ISSUED row) and mirrored at the DB level by the guarded upsert in
-- internal/store/pcc_repo.go, which refuses to change any column of an
-- ISSUED row except the ISSUED -> EXPIRED status transition — so no
-- trigger is needed.
--
-- Dual control is engine-enforced (reviewer != submitter), mirroring the
-- onboarding maker-checker pattern; the columns below carry both parties.
--
-- One ACTIVE application per employer per year: enforced by the partial
-- unique index below (terminal REJECTED/EXPIRED rows free the slot).
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS pcc_application (
    tenant_id        TEXT NOT NULL,
    id               TEXT NOT NULL,
    employer_id      TEXT NOT NULL,
    period_year      INT NOT NULL CHECK (period_year BETWEEN 2004 AND 2200), -- PRA 2014 regime starts 2004
    status           TEXT NOT NULL DEFAULT 'DRAFT'
                     CHECK (status IN ('DRAFT','EVIDENCE_READY','SUBMITTED','ISSUED','REJECTED','EXPIRED')),
    contributions_clear BOOLEAN NOT NULL DEFAULT FALSE, -- no outstanding penalty arrears = clean remittance record
    group_life_valid    BOOLEAN NOT NULL DEFAULT FALSE, -- PRA 2014 s.4(5) group life cover verified
    penalties_outstanding_kobo BIGINT NOT NULL DEFAULT 0, -- unpaid late-remittance penalty arrears (kobo)
    evidence         JSONB,                        -- the generated evidence pack; NULL until first RefreshEvidence
    submitted_by     TEXT,                         -- maker (staff); NULL until SUBMITTED
    submitted_at     TIMESTAMPTZ,
    reviewed_by      TEXT,                         -- checker (staff, != submitted_by); NULL until review
    reviewed_at      TIMESTAMPTZ,
    cert_ref         TEXT,                         -- PCC-{tenant}-{year}-{seq}; NULL until ISSUED
    issued_at        TIMESTAMPTZ,                  -- NULL until ISSUED
    expires_at       TIMESTAMPTZ,                  -- issued_at + 1 year (PCC validity); NULL until ISSUED
    notes            TEXT NOT NULL DEFAULT '',     -- review reason / free-text notes
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- One ACTIVE application per employer per year: a rejected or expired
-- application frees the slot for a fresh one.
CREATE UNIQUE INDEX IF NOT EXISTS pcc_application_active_uniq
    ON pcc_application (tenant_id, employer_id, period_year)
    WHERE status NOT IN ('REJECTED','EXPIRED');

-- Per-employer history scans + boot rehydration per tenant.
CREATE INDEX IF NOT EXISTS pcc_application_employer_idx
    ON pcc_application (tenant_id, employer_id, period_year, id);

COMMENT ON TABLE pcc_application IS
    'PenCom Pension Clearance Certificate applications (0024, Wave 12 Track A). Evidence-pack lifecycle DRAFT->EVIDENCE_READY->SUBMITTED->ISSUED|REJECTED, ISSUED->EXPIRED. Not WORM; ISSUED rows immutable (engine-enforced, mirrored by guarded upsert in store.PCCRepo). One active application per employer/year via partial unique index.';

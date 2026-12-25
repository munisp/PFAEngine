-- 0030_migration.sql — Wave 13 Track E: M&A book-migration suite
-- (migration_batch / migration_map / rsa_merge) + benefits-SLA timestamp
-- parity on benefit_claim.
--
-- Context: PenCom recapitalization (deadline 30 Jun 2027) is driving PFA
-- consolidation (Trustfund+Premium merger announced Jul 2026). The
-- platform needs migration tooling distinct from the Wave-10 legacy
-- entitlement ingestion (internal/legacy — read-model feeds): a staff-run
-- suite that imports a block of RSAs from an acquired book in batches,
-- records the dual-running mapping (source-system ref ↔ platform
-- member/RSA id so BOTH systems reconcile during the transition), and
-- dual-controls RSA duplicate merges. It reuses the Wave-10 idempotency
-- philosophy (tenant|source_ref anchor, all-or-nothing validation) but
-- owns its own tables.
--
-- migration_batch: one book-migration batch. Dual control on apply: the
-- applier must differ from the creator (engine-enforced; applied_by/at
-- recorded here). Status OPEN -> (VALIDATING) -> APPLIED; CLOSED for
-- batches abandoned before apply. Mutable operational state (like
-- group_life_policy in 0025) — NOT WORM; the money truth of any balance
-- move stays in the WORM ledger via the posting instruction the merge
-- execution emits (ledger_ref).
--
-- migration_map: one row per imported source-system reference in a
-- batch. The (tenant, batch, source_ref) primary key makes a replayed
-- row an idempotent no-op, never a duplicate mapping. rsa_pin is
-- nullable: a source ref may map to a person whose PenCom RSA PIN is
-- not yet assigned at import time.
--
-- rsa_merge: the authoritative, dual-controlled merge DECISION record
-- for a duplicate RSA pair. This suite operates at the MAPPING level:
-- execute emits a ledger posting INSTRUCTION (ledger_ref, deterministic
-- RSAMERGE:{tenant}:{id}) that the job layer can post later — the
-- engine-level balance move inside internal/member is a documented
-- follow-up, deliberately not done here (member engine state is owned
-- by Wave 13 Track B). Status PROPOSED -> APPROVED -> EXECUTED, or
-- PROPOSED/APPROVED -> REJECTED; approver must differ from proposer.
--
-- benefit_claim (from 0001): the runtime source of truth for benefit
-- claims is the state_snapshot JSONB payload (kind "benefit.claim") —
-- this table predates the snapshot engine and is kept for downstream
-- SQL reporting. paid_at is added NULLABLE for the 48-hour benefits SLA
-- (decided -> paid leg); existing rows backfill from the snapshot
-- payload (Claim.PaidAt) when/if SQL reporting needs them. No default,
-- no rewrite — the snapshot payload is untouched.

CREATE TABLE IF NOT EXISTS migration_batch (
    tenant_id     TEXT NOT NULL,
    id            TEXT NOT NULL,              -- mig-<n>, engine-assigned per tenant
    source_system TEXT NOT NULL,              -- e.g. TRUSTFUND-LEGACY, PREMIUM-ABS
    label         TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','VALIDATING','APPLIED','CLOSED')),
    rows_total    INT NOT NULL DEFAULT 0,
    rows_applied  INT NOT NULL DEFAULT 0,
    created_by    TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    applied_by    TEXT,                       -- dual control: engine enforces applied_by <> created_by
    applied_at    TIMESTAMPTZ,
    notes         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, id)
);

CREATE TABLE IF NOT EXISTS migration_map (
    tenant_id   TEXT NOT NULL,
    batch_id    TEXT NOT NULL,
    source_ref  TEXT NOT NULL,                -- durable ref from the source system; idempotency anchor
    member_id   TEXT NOT NULL,                -- platform member/person id
    rsa_pin     TEXT,                         -- PenCom RSA PIN; NULL until assigned
    row_status  TEXT NOT NULL DEFAULT 'PENDING' CHECK (row_status IN ('PENDING','APPLIED','SKIPPED','ERROR')),
    error       TEXT NOT NULL DEFAULT '',
    applied_at  TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, batch_id, source_ref),
    FOREIGN KEY (tenant_id, batch_id) REFERENCES migration_batch (tenant_id, id)
);

-- Dual-running reconciliation lookup: source_ref -> member/RSA across
-- every applied batch of the tenant.
CREATE INDEX IF NOT EXISTS migration_map_source_ref
    ON migration_map (tenant_id, source_ref);

CREATE TABLE IF NOT EXISTS rsa_merge (
    tenant_id     TEXT NOT NULL,
    id            TEXT NOT NULL,              -- mrg-<n>, engine-assigned per tenant
    primary_rsa   TEXT NOT NULL,              -- surviving RSA (PIN or RSA id)
    duplicate_rsa TEXT NOT NULL,              -- duplicate RSA folded into the primary
    status        TEXT NOT NULL DEFAULT 'PROPOSED' CHECK (status IN ('PROPOSED','APPROVED','EXECUTED','REJECTED')),
    proposed_by   TEXT NOT NULL,
    proposed_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_by   TEXT,                       -- dual control: engine enforces approved_by <> proposed_by
    approved_at   TIMESTAMPTZ,
    executed_at   TIMESTAMPTZ,
    ledger_ref    TEXT,                       -- deterministic posting instruction ref RSAMERGE:{tenant}:{id}
    PRIMARY KEY (tenant_id, id)
);

-- At most one ACTIVE merge (PROPOSED or APPROVED) per duplicate RSA per
-- tenant: a second proposal for the same duplicate is a conflict, never a
-- silent queue. EXECUTED/REJECTED rows are history and do not block.
CREATE UNIQUE INDEX IF NOT EXISTS rsa_merge_active_duplicate
    ON rsa_merge (tenant_id, duplicate_rsa)
    WHERE status IN ('PROPOSED','APPROVED');

-- Benefits-SLA timestamp parity (see header comment): decided_at already
-- exists (0001); paid_at is the nullable decided -> paid leg.
ALTER TABLE benefit_claim ADD COLUMN IF NOT EXISTS paid_at TIMESTAMPTZ;

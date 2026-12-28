-- 0045_coop_unions.sql — Wave 33 Track 2: union-anchored group
-- micropension for the informal sector (market unions, okada/keke
-- cooperatives, trade associations). Durable registry behind
-- internal/coop (engine) and internal/store.CoopRepo (write-through).
--
-- Model:
--   coop_union      — the union/cooperative master record (reference
--                     data; status ACTIVE/SUSPENDED is mutable, history
--                     is never deleted — suspension only halts FUTURE
--                     debits).
--   coop_member     — the membership register: one row per
--                     (union, member_ref) with the contracted weekly
--                     micro-contribution. Status is mutable
--                     (ACTIVE/PAUSED/EXITED) — a paused member keeps
--                     their history; an exited member is never debited
--                     again but their debit runs remain.
--   coop_debit_run  — the MONEY TRUTH: one append-only row per
--                     (union, member, week) debit attempt, POSTED /
--                     FAILED / SKIPPED with reason and the deterministic
--                     ledger reference. WORM: UPDATE and DELETE are
--                     blocked by trigger (reject_innovation_mutation,
--                     0013), so the collection audit trail can never be
--                     rewritten or swept.
--
-- Money is integer kobo (DA-03). The contracted weekly amount is bounded
-- ₦200–₦50,000 (20000–5000000 kobo) — the informal-sector micro band;
-- anything outside it is rejected at the DB level too, not just in the
-- engine.
--
-- Idempotency: (tenant_id, union_id, member_ref, week_start) is UNIQUE on
-- coop_debit_run — a re-run of the same market-week can never double-
-- record; the ledger_ref (coop:debit:{union}:{member}:{week}) is
-- additionally UNIQUE so a double-post is impossible even across unions
-- (the ref embeds the union).
--
-- Grants: pfaengine_app inherits privileges via the ALTER DEFAULT
-- PRIVILEGES established in 0013; WORM enforcement is by trigger.
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS, DROP TRIGGER IF EXISTS
-- + CREATE TRIGGER, CREATE OR REPLACE FUNCTION.

CREATE TABLE IF NOT EXISTS coop_union (
    tenant_id   TEXT NOT NULL,
    id          TEXT NOT NULL,
    name        TEXT NOT NULL,
    sector      TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL DEFAULT '',
    lga         TEXT NOT NULL DEFAULT '',
    admin_name  TEXT NOT NULL DEFAULT '',
    admin_phone TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'SUSPENDED')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- Staff-portal union list scans per tenant.
CREATE INDEX IF NOT EXISTS coop_union_tenant_idx
    ON coop_union (tenant_id, created_at, id);

CREATE TABLE IF NOT EXISTS coop_member (
    tenant_id          TEXT NOT NULL,
    union_id           TEXT NOT NULL,
    member_ref         TEXT NOT NULL,
    weekly_amount_kobo INTEGER NOT NULL
        CHECK (weekly_amount_kobo BETWEEN 20000 AND 5000000), -- ₦200–₦50,000
    status             TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'PAUSED', 'EXITED')),
    joined_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, union_id, member_ref),
    FOREIGN KEY (tenant_id, union_id) REFERENCES coop_union (tenant_id, id)
);

-- Per-union roster + per-member "my unions" lookup.
CREATE INDEX IF NOT EXISTS coop_member_union_idx
    ON coop_member (tenant_id, union_id, status);
CREATE INDEX IF NOT EXISTS coop_member_ref_idx
    ON coop_member (tenant_id, member_ref);

CREATE TABLE IF NOT EXISTS coop_debit_run (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id   TEXT NOT NULL,
    union_id    TEXT NOT NULL,
    week_start  DATE NOT NULL,
    member_ref  TEXT NOT NULL,
    amount_kobo BIGINT NOT NULL CHECK (amount_kobo >= 0),
    ledger_ref  TEXT NOT NULL,
    status      TEXT NOT NULL CHECK (status IN ('POSTED', 'FAILED', 'SKIPPED')),
    reason      TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, union_id, member_ref, week_start),
    FOREIGN KEY (tenant_id, union_id) REFERENCES coop_union (tenant_id, id)
);

-- The ledger reference is the idempotency key end to end. Ledger refs
-- are tenant-scoped (the journal itself is per-tenant), so uniqueness is
-- (tenant_id, ledger_ref): two tenants both operating a union "cu-1"
-- never collide.
CREATE UNIQUE INDEX IF NOT EXISTS coop_debit_run_ledger_ref_uidx
    ON coop_debit_run (tenant_id, ledger_ref);

-- Dashboard aggregation scans per union, newest first.
CREATE INDEX IF NOT EXISTS coop_debit_run_union_idx
    ON coop_debit_run (tenant_id, union_id, week_start);

-- WORM: the debit run is money truth — no update, no delete, ever.
-- A wrong run is corrected by a compensating ledger entry, not by
-- rewriting history.
DROP TRIGGER IF EXISTS coop_debit_run_worm ON coop_debit_run;
CREATE TRIGGER coop_debit_run_worm
    BEFORE UPDATE OR DELETE ON coop_debit_run
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

COMMENT ON TABLE coop_union IS
    'Union/cooperative master record (0045). Reference data: status ACTIVE/SUSPENDED is mutable; suspension halts future debits, history is never deleted.';
COMMENT ON TABLE coop_member IS
    'Union membership register (0045). Mutable operational state (pause/exit); the contracted weekly amount is bounded ₦200–₦50,000. Money truth stays in coop_debit_run + the WORM ledger.';
COMMENT ON TABLE coop_debit_run IS
    'Weekly market-day micro-debit attempts (0045). WORM money truth: one row per (union, member, week), POSTED/FAILED/SKIPPED with the deterministic ledger ref. Append-only.';

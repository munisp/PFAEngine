-- 0017_ledger_hardening.sql — Wave 5 ledger hardening.
--
-- Closes the three Wave 2 follow-ups recorded in internal/store/ledger_repo.go:
--
--   1. Monotonic replay order: ledger_entry gains `seq BIGINT UNIQUE`, a
--      cluster-wide monotonic sequence. Durable replay order becomes
--      (tenant_id, seq) — strictly monotonic, no (posted_at, id) tie-break
--      on same-microsecond entries. Existing rows are backfilled
--      deterministically in the OLD replay order (posted_at, id) so replay
--      of a pre-0017 journal yields byte-identical entry order.
--
--   2. Chart of accounts: new ledger_account (tenant_id, account_id, type,
--      opened_at, metadata jsonb), backfilled from DISTINCT accounts in
--      ledger_posting joined to ledger_entry for the tenant. Type is
--      'UNKNOWN' for backfilled rows — ledger_posting carries no type —
--      services upsert the real type on OpenAccount (LedgerAccountRepo).
--
--   3. Tenant-scoped uniqueness: PK stays on id (see TRADEOFF below) plus a
--      UNIQUE (tenant_id, id) constraint. id is globally unique (the
--      ledger_posting FK entry_id REFERENCES ledger_entry(id) forces it),
--      so the composite constraint is naturally satisfied today; it (a)
--      documents/enforces the platform convention that every tenant row is
--      addressable by (tenant_id, ...), (b) creates the index needed for
--      tenant-scoped joins/FKs later, and (c) makes any accidental
--      cross-tenant id reuse immediately detectable at the constraint.
--
-- TRADEOFF — why the PK is NOT swapped to (tenant_id, id):
--   ledger_posting.entry_id REFERENCES ledger_entry(id) requires id to be
--   unique on its own. A composite PK would either (a) keep a redundant
--   UNIQUE(id) anyway (no gain, extra index), or (b) require migrating the
--   ledger_posting FK to (tenant_id, entry_id) — adding a tenant_id column
--   to a LIVE WORM table (0013 triggers), backfilling it (an UPDATE the
--   WORM trigger rightly rejects), dropping/re-adding the FK, and risking
--   trigger downtime. That is a data migration, not schema hardening, and
--   it buys nothing the additive UNIQUE(tenant_id, id) does not already
--   give. Decision: PK stays id; composite uniqueness is additive. The
--   FK-aware full composite-PK migration is deferred to a dedicated,
--   maintenance-window migration if ever required.
--
-- WORM safety of the backfill: the seq backfill is an UPDATE on
-- ledger_entry, which the 0013 ledger_entry_worm trigger rejects. The
-- migration therefore runs it under session_replication_role='replica'
-- (row triggers suppressed) inside one transaction, then restores
-- 'origin'. This is the controlled, superuser-only exception to WORM:
-- the migration runs as postgres (DDL role per 0013), never as
-- pfaengine_app, and the trigger itself is never dropped — there is no
-- window in which application roles can mutate the journal. The triggers
-- still fire for every other statement; verified live after apply.
--
-- ledger_account is deliberately NOT under the WORM triggers: account
-- metadata (display name, type correction from UNKNOWN, closing an
-- account) is legitimately mutable, unlike journal rows. Journal
-- immutability (entries/postings) is unchanged. pfaengine_app therefore
-- keeps UPDATE/DELETE on ledger_account (granted via the 0013 default
-- privileges; re-asserted below for replay robustness).
--
-- Idempotent: IF NOT EXISTS everywhere, constraint creation guarded by
-- pg_constraint, backfill is a no-op once seq is populated (WHERE seq IS
-- NULL), ledger_account backfill is ON CONFLICT DO NOTHING.

-- --- 1. ledger_entry.seq -----------------------------------------------------
ALTER TABLE ledger_entry ADD COLUMN IF NOT EXISTS seq BIGINT;
CREATE SEQUENCE IF NOT EXISTS ledger_entry_seq_seq;

-- Deterministic backfill in the legacy replay order (posted_at, id), offset
-- past any already-populated seq so re-application stays a no-op. Runs with
-- row triggers suppressed (see header); never mutates any other column.
SET session_replication_role = 'replica';
UPDATE ledger_entry e
SET seq = r.new_seq
FROM (
    SELECT id,
           row_number() OVER (ORDER BY posted_at, id)
               + COALESCE((SELECT max(seq) FROM ledger_entry), 0) AS new_seq
    FROM ledger_entry
    WHERE seq IS NULL
) r
WHERE e.id = r.id AND e.seq IS NULL;
SET session_replication_role = 'origin';

-- Wire the default + sequence ownership for all future inserts.
ALTER TABLE ledger_entry ALTER COLUMN seq SET DEFAULT nextval('ledger_entry_seq_seq');
SELECT setval('ledger_entry_seq_seq', GREATEST((SELECT COALESCE(max(seq), 0) FROM ledger_entry), 1));
ALTER SEQUENCE ledger_entry_seq_seq OWNED BY ledger_entry.seq;
ALTER TABLE ledger_entry ALTER COLUMN seq SET NOT NULL;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ledger_entry_seq_key') THEN
        ALTER TABLE ledger_entry ADD CONSTRAINT ledger_entry_seq_key UNIQUE (seq);
    END IF;
END
$$;

-- --- 2. tenant-scoped uniqueness (additive; PK stays id — see header) -------
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ledger_entry_tenant_id_key') THEN
        ALTER TABLE ledger_entry ADD CONSTRAINT ledger_entry_tenant_id_key UNIQUE (tenant_id, id);
    END IF;
END
$$;

-- Per-tenant replay index: Restore/LoadAll read (tenant_id, seq) order.
CREATE INDEX IF NOT EXISTS ledger_entry_tenant_seq_idx ON ledger_entry (tenant_id, seq);

COMMENT ON COLUMN ledger_entry.seq IS
    'Monotonic replay order (0017). Backfilled in legacy (posted_at, id) order; new rows take nextval(ledger_entry_seq_seq). Durable journal order is (tenant_id, seq).';
COMMENT ON CONSTRAINT ledger_entry_tenant_id_key ON ledger_entry IS
    'Platform-convention composite uniqueness (0017). Naturally satisfied because id is globally unique (ledger_posting FK); documents tenant addressability and makes cross-tenant id reuse detectable. PK deliberately remains id — see 0017 header.';

-- --- 3. ledger_account (chart of accounts registry) --------------------------
CREATE TABLE IF NOT EXISTS ledger_account (
    tenant_id   TEXT        NOT NULL,
    account_id  TEXT        NOT NULL,
    type        TEXT        NOT NULL DEFAULT 'UNKNOWN',
    opened_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    metadata    JSONB       NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (tenant_id, account_id)
);

COMMENT ON TABLE ledger_account IS
    'Chart of accounts registry (0017). NOT under the 0013 WORM triggers: account metadata (type correction from backfill UNKNOWN, display metadata, future close/status) is legitimately mutable — WORM applies to the journal (ledger_entry/ledger_posting), never to the registry. Backfilled from DISTINCT postings; services upsert on OpenAccount via store.LedgerAccountRepo.';

-- Backfill from the durable journal: earliest posting time = opened_at.
-- Type is UNKNOWN because ledger_posting carries no account-type column.
INSERT INTO ledger_account (tenant_id, account_id, type, opened_at)
SELECT e.tenant_id, p.account_id, 'UNKNOWN', min(e.posted_at)
FROM ledger_posting p
JOIN ledger_entry e ON e.id = p.entry_id
GROUP BY e.tenant_id, p.account_id
ON CONFLICT (tenant_id, account_id) DO NOTHING;

-- --- grants (re-assert 0013 posture; guarded for replay on minimal restores) -
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_app') THEN
        -- Registry is mutable (see COMMENT ON TABLE): full DML.
        GRANT SELECT, INSERT, UPDATE, DELETE ON ledger_account TO pfaengine_app;
        -- New entries need nextval(ledger_entry_seq_seq).
        GRANT USAGE, SELECT ON SEQUENCE ledger_entry_seq_seq TO pfaengine_app;
    END IF;
END
$$;

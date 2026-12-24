-- 0013_worm_ledger.sql — database-layer WORM enforcement + role split.
--
-- Audit finding (Wave 2): ledger_entry/ledger_posting had no immutability
-- control at all, and audit_event/kyc_record/statement_record relied on
-- REVOKE ... FROM PUBLIC. REVOKE does not bind the table owner, and every
-- service connected as the postgres SUPERUSER (the owner), so the REVOKE
-- was void where it mattered most. This migration fixes both at the
-- database layer:
--
--   1. BEFORE UPDATE OR DELETE triggers on all five WORM tables
--      (ledger_entry, ledger_posting, audit_event, kyc_record,
--      statement_record). Row triggers fire for every role — including
--      the table owner and superusers — so mutation is rejected no matter
--      which credential is used. INSERT stays legal by design: ledger
--      corrections are reversal ENTRIES (ledger_entry.reversal_of), never
--      edits, and KYC/statement corrections are new rows. Verified: no
--      UPDATE/DELETE against these tables exists anywhere in cmd/ or
--      internal/ (grep, Wave 2).
--
--   2. Role split (least privilege):
--        postgres              — superuser, DDL only (cmd/migrate).
--        pfaengine_app         — LOGIN, DML on public tables; UPDATE/DELETE
--                                revoked on the five WORM tables (defence in
--                                depth behind the triggers). Used by the Go
--                                service DSNs in deploy/docker-compose.yml.
--        pfaengine_replication — LOGIN + REPLICATION, SELECT on the
--                                pfaengine_pub tables (0011) for Debezium
--                                pgoutput. See docs/RUNBOOK-DB.md.
--      Passwords are intentionally NOT set here: migrations run through
--      cmd/migrate (lib/pq, no psql \set), so a role created without a
--      password simply cannot log in until ops sets one — fail-closed.
--      docs/RUNBOOK-DB.md documents the ALTER ROLE bootstrap + rotation.
--
-- Idempotent: DROP TRIGGER IF EXISTS + CREATE TRIGGER, CREATE OR REPLACE
-- FUNCTION, role creation guarded by pg_roles, and GRANT/REVOKE are
-- naturally repeatable. Re-applying this file is a no-op.

-- Generic append-only blocker, reused from 0007_innovations.sql
-- (TG_TABLE_NAME-aware, so one function serves every WORM trigger).
-- CREATE OR REPLACE keeps this file self-contained if applied standalone.
CREATE OR REPLACE FUNCTION reject_innovation_mutation() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only (WORM)', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

-- --- WORM triggers: ledger_entry / ledger_posting (0001) -------------------
DROP TRIGGER IF EXISTS ledger_entry_worm ON ledger_entry;
CREATE TRIGGER ledger_entry_worm
    BEFORE UPDATE OR DELETE ON ledger_entry
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

DROP TRIGGER IF EXISTS ledger_posting_worm ON ledger_posting;
CREATE TRIGGER ledger_posting_worm
    BEFORE UPDATE OR DELETE ON ledger_posting
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- --- WORM triggers: audit_event (0001) --------------------------------------
DROP TRIGGER IF EXISTS audit_event_worm ON audit_event;
CREATE TRIGGER audit_event_worm
    BEFORE UPDATE OR DELETE ON audit_event
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- --- WORM triggers: kyc_record / statement_record (0002) --------------------
DROP TRIGGER IF EXISTS kyc_record_worm ON kyc_record;
CREATE TRIGGER kyc_record_worm
    BEFORE UPDATE OR DELETE ON kyc_record
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

DROP TRIGGER IF EXISTS statement_record_worm ON statement_record;
CREATE TRIGGER statement_record_worm
    BEFORE UPDATE OR DELETE ON statement_record
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- --- Roles (no passwords — see header; bootstrap in docs/RUNBOOK-DB.md) -----
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_app') THEN
        CREATE ROLE pfaengine_app LOGIN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_replication') THEN
        CREATE ROLE pfaengine_replication LOGIN REPLICATION;
    END IF;
END
$$;

COMMENT ON ROLE pfaengine_app IS
    'DML-only application role (0013). No DDL, no superuser. UPDATE/DELETE revoked on the five WORM tables; triggers reject mutation regardless of role.';
COMMENT ON ROLE pfaengine_replication IS
    'Logical-replication role for Debezium pgoutput (0013): REPLICATION privilege + SELECT on the pfaengine_pub tables.';

-- --- pfaengine_app grants ----------------------------------------------------
-- CONNECT on the current database (name resolved at apply time so the
-- migration stays portable across pfaengine / test databases).
DO $$
BEGIN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO pfaengine_app', current_database());
END
$$;

GRANT USAGE ON SCHEMA public TO pfaengine_app;

-- DML on every existing table, then carve the five WORM tables back to
-- SELECT/INSERT (append-only) — matching the trigger semantics.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO pfaengine_app;
REVOKE UPDATE, DELETE ON
    ledger_entry, ledger_posting, audit_event, kyc_record, statement_record
    FROM pfaengine_app;

-- Sequences (audit_event.seq BIGSERIAL, etc.) need USAGE for nextval().
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO pfaengine_app;

-- Future tables/sequences created by the postgres superuser (cmd/migrate)
-- inherit the same posture. Future WORM tables must re-REVOKE in their own
-- migration (same pattern as the five above).
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO pfaengine_app;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO pfaengine_app;

-- --- pfaengine_replication grants --------------------------------------------
-- pgoutput logical decoding: REPLICATION (on the role) + SELECT on every
-- table in the pfaengine_pub publication (0011_cdc.sql).
DO $$
BEGIN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO pfaengine_replication', current_database());
END
$$;
GRANT USAGE ON SCHEMA public TO pfaengine_replication;
GRANT SELECT ON
    person, member, rsa_account, employer,
    contribution, contribution_schedule,
    fund, fund_price, unit_holding,
    ops_case, state_snapshot, benefit_claim
    TO pfaengine_replication;

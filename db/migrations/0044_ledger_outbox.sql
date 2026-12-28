-- 0044_ledger_outbox.sql — transactional outbox for ledger events (Wave 32).
--
-- Audit finding (Wave 32 fund-flow review): the ledger committed money to
-- the WORM journal and then published ledger.entry.posted to Kafka/Dapr
-- AFTER the commit, fire-and-forget (stream.BusAdapter logs and swallows
-- publish failures). A broker outage or process crash between commit and
-- publish silently lost the money event — notifications, audit streaming,
-- analytics and Mojaloop ops consumers never saw a posting that had
-- already moved value. That is a confidence-destroying inconsistency.
--
-- Fix (transactional outbox): every ledger_entry insert now also writes
-- exactly one ledger_outbox row IN THE SAME DATABASE TRANSACTION
-- (store.LedgerRepo.SaveEntry). If the journal commit succeeds the event
-- is durably queued; if the transaction rolls back no phantom event can
-- exist. A relay (internal/stream.OutboxRelay, run by member-svc) drains
-- unpublished rows to the event backbone with at-least-once semantics and
-- marks published_at only after the broker acknowledges.
--
-- Delivery semantics: at-least-once. The happy-path direct publish (the
-- engine's SetBus fanout) stays for low latency, so a row may be
-- published twice (direct + relay). Consumers MUST dedupe on
-- (topic, aggregate_id): the relay sets aggregate_id = ledger entry id,
-- which is deterministic. The payload is identical either way.
--
-- Immutability: payload columns are frozen by trigger (a rewritten event
-- is a broken audit trail); only the relay bookkeeping columns
-- (published_at, attempts, last_error) may change. DELETE is blocked —
-- the outbox doubles as the durable event audit log (NFR-05 replay).
-- Retention/archival is a deliberate future ops decision, never a silent
-- table sweep.
--
-- Grants: pfaengine_app inherits SELECT/INSERT/UPDATE via the ALTER
-- DEFAULT PRIVILEGES established in 0013; the trigger (not REVOKE) is the
-- enforcement because the relay legitimately updates bookkeeping columns.
--
-- Idempotent: CREATE TABLE IF NOT EXISTS, CREATE INDEX IF NOT EXISTS,
-- CREATE OR REPLACE FUNCTION, DROP TRIGGER IF EXISTS + CREATE TRIGGER.

CREATE TABLE IF NOT EXISTS ledger_outbox (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id    TEXT        NOT NULL,
    entry_id     TEXT        NOT NULL,
    topic        TEXT        NOT NULL,
    payload      JSONB       NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ,
    attempts     INTEGER     NOT NULL DEFAULT 0,
    last_error   TEXT
);

-- One event per journal entry (entry_id is the idempotency key end to end).
CREATE UNIQUE INDEX IF NOT EXISTS ledger_outbox_entry_uidx
    ON ledger_outbox (entry_id);

-- The relay's poll is a partial index scan over the unpublished tail.
CREATE INDEX IF NOT EXISTS ledger_outbox_pending_idx
    ON ledger_outbox (id) WHERE published_at IS NULL;

-- Payload freeze: reject any UPDATE touching the event content columns.
CREATE OR REPLACE FUNCTION ledger_outbox_payload_guard() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.entry_id IS DISTINCT FROM OLD.entry_id
       OR NEW.topic    IS DISTINCT FROM OLD.topic
       OR NEW.payload  IS DISTINCT FROM OLD.payload THEN
        RAISE EXCEPTION 'ledger_outbox payload columns are immutable (id=%)', OLD.id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS ledger_outbox_payload_guard_trg ON ledger_outbox;
CREATE TRIGGER ledger_outbox_payload_guard_trg
    BEFORE UPDATE ON ledger_outbox
    FOR EACH ROW EXECUTE FUNCTION ledger_outbox_payload_guard();

-- No deletes: reuse the house append-only blocker (0013/0007).
DROP TRIGGER IF EXISTS ledger_outbox_worm ON ledger_outbox;
CREATE TRIGGER ledger_outbox_worm
    BEFORE DELETE ON ledger_outbox
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- 0039_mojaloop_bulk.sql — Wave 20: FSPIOP bulk transfers +
-- transaction-requests (request-to-pay) durability (NFR-10).
--
-- Two additions on top of 0037/0038:
--
--   1. bulk_transfer_id on mojaloop_transfer — nullable; NULL marks a
--      transfer that was NOT part of an FSPIOP /bulkTransfers batch (or
--      a pre-0039 row). Batch items keep the SAME ledger refs
--      (mojaloop:in:{transferId} receive, mojaloop:out:{id} reserve) as
--      single transfers — the batch anchor is protocol state, never a
--      money path.
--
--   2. mojaloop_bulk — one row per bulkTransferId
--      (tenant_id + bulk_transfer_id PK is the batch idempotency
--      anchor): a replayed bulk with identical content_hash is a
--      duplicate; a replay with DIFFERENT content is a conflict (409)
--      detected at the engine layer. state RECEIVED -> COMMITTED;
--      COMMITTED is terminal (WORM — a committed batch never re-opens:
--      the all-or-nothing money postings already landed).
--
--   3. mojaloop_txn_request — inbound FSPIOP /transactionRequests
--      (request-to-pay): a counterparty asks a member to pay. The
--      member approves (converts into an outbound payout through the
--      existing payer path, transfer_id recorded) or declines.
--      PENDING -> APPROVED | DECLINED; APPROVED and DECLINED are BOTH
--      terminal (WORM) — an approved request can never re-pay, a
--      declined request never re-opens. content_hash anchors the same
--      idempotent-replay / conflict contract as mojaloop_bulk.
--
-- WORM style mirrors 0013/0037: BEFORE UPDATE OR DELETE trigger,
-- deletes always rejected, updates to terminal rows rejected;
-- re-appliable (CREATE OR REPLACE FUNCTION, DROP/CREATE TRIGGER).
-- The money truth stays in the WORM ledger; these tables are the
-- idempotency + rehydration anchors.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS, CREATE TABLE/INDEX IF NOT
-- EXISTS, CREATE OR REPLACE FUNCTION, DROP TRIGGER IF EXISTS +
-- CREATE TRIGGER.

ALTER TABLE mojaloop_transfer
    ADD COLUMN IF NOT EXISTS bulk_transfer_id TEXT; -- NULL = not part of a batch (or pre-0039 row)

-- Batch membership scans (restore + per-bulk result reporting).
CREATE INDEX IF NOT EXISTS mojaloop_transfer_bulk_idx
    ON mojaloop_transfer (tenant_id, bulk_transfer_id)
    WHERE bulk_transfer_id IS NOT NULL;

COMMENT ON COLUMN mojaloop_transfer.bulk_transfer_id IS
    'FSPIOP bulkTransferId when the transfer was posted as part of a /bulkTransfers batch; NULL for single transfers and pre-0039 rows.';

CREATE TABLE IF NOT EXISTS mojaloop_bulk (
    tenant_id        TEXT NOT NULL,
    bulk_transfer_id TEXT NOT NULL,              -- FSPIOP bulkTransferId (batch idempotency anchor)
    direction        TEXT NOT NULL CHECK (direction IN ('IN','OUT')),
    state            TEXT NOT NULL DEFAULT 'RECEIVED'
                     CHECK (state IN ('RECEIVED','COMMITTED')),
    item_count       INTEGER NOT NULL CHECK (item_count > 0),
    content_hash     TEXT NOT NULL DEFAULT '',    -- replay contract: identical content = duplicate, different = conflict
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, bulk_transfer_id)
);

CREATE INDEX IF NOT EXISTS mojaloop_bulk_tenant_idx
    ON mojaloop_bulk (tenant_id, created_at, bulk_transfer_id);

CREATE TABLE IF NOT EXISTS mojaloop_txn_request (
    tenant_id      TEXT NOT NULL,
    txn_request_id TEXT NOT NULL,                -- FSPIOP transactionRequestId (idempotency anchor)
    state          TEXT NOT NULL DEFAULT 'PENDING'
                   CHECK (state IN ('PENDING','APPROVED','DECLINED')),
    rsa_pin        TEXT NOT NULL,                -- the member RSA asked to pay (payer)
    counterparty   TEXT NOT NULL DEFAULT '',      -- the requesting counterparty MSISDN (payee)
    amount_kobo    BIGINT NOT NULL CHECK (amount_kobo > 0),
    currency       TEXT NOT NULL DEFAULT 'NGN',
    transfer_id    TEXT,                          -- linked outbound payout transfer after APPROVED
    content_hash   TEXT NOT NULL DEFAULT '',      -- replay contract (same as mojaloop_bulk)
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, txn_request_id)
);

CREATE INDEX IF NOT EXISTS mojaloop_txn_request_tenant_idx
    ON mojaloop_txn_request (tenant_id, created_at, txn_request_id);

-- Terminal-state WORM for both tables (mirrors
-- reject_mojaloop_terminal_mutation in 0037): deletes always rejected;
-- updates to a terminal row rejected.
--   mojaloop_bulk:        COMMITTED is terminal.
--   mojaloop_txn_request: APPROVED and DECLINED are terminal.
CREATE OR REPLACE FUNCTION reject_mojaloop_bulk_terminal_mutation() RETURNS trigger AS $$
DECLARE
    rid      TEXT;
    terminal BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only (WORM)', TG_TABLE_NAME;
    END IF;
    -- plpgsql plans each expression lazily, so the OLD.<column> reads
    -- below only ever evaluate against their own table's tuple type.
    IF TG_TABLE_NAME = 'mojaloop_bulk' THEN
        rid := OLD.bulk_transfer_id;
        terminal := OLD.state = 'COMMITTED';
    ELSE
        rid := OLD.txn_request_id;
        terminal := OLD.state IN ('APPROVED','DECLINED');
    END IF;
    IF terminal THEN
        RAISE EXCEPTION '% row % is terminal (%) — append-only (WORM)',
            TG_TABLE_NAME, rid, OLD.state;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS mojaloop_bulk_worm ON mojaloop_bulk;
CREATE TRIGGER mojaloop_bulk_worm
    BEFORE UPDATE OR DELETE ON mojaloop_bulk
    FOR EACH ROW EXECUTE FUNCTION reject_mojaloop_bulk_terminal_mutation();

DROP TRIGGER IF EXISTS mojaloop_txn_request_worm ON mojaloop_txn_request;
CREATE TRIGGER mojaloop_txn_request_worm
    BEFORE UPDATE OR DELETE ON mojaloop_txn_request
    FOR EACH ROW EXECUTE FUNCTION reject_mojaloop_bulk_terminal_mutation();

COMMENT ON TABLE mojaloop_bulk IS
    'FSPIOP /bulkTransfers batches (0039). Terminal-state WORM (COMMITTED immutable, deletes rejected). Batch anchor only — money postings keep the per-transfer refs mojaloop:{in|out}:{transferId} on mojaloop_transfer.';
COMMENT ON TABLE mojaloop_txn_request IS
    'FSPIOP /transactionRequests (request-to-pay, 0039). Terminal-state WORM (APPROVED/DECLINED immutable, deletes rejected). APPROVED links the outbound payout via transfer_id; the payout itself lives on mojaloop_transfer.';

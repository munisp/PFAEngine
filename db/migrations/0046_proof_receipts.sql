-- 0046_proof_receipts.sql — PROOF OF PENSION: member-verifiable
-- contribution receipts (Wave 33, RADICAL-TRANSPARENCY).
--
-- Rationale: a Nigerian pension member's deepest distrust is "my
-- contribution left my payslip — prove it reached my RSA." Every
-- ledger.entry.posted event (the journal commit that already moved value,
-- Wave 32 outbox) now also mints exactly one proof_receipt row: a
-- SHA-256 hash-chained, per-tenant, transparency-log-style receipt the
-- member (or any third party) can independently recompute — the hash
-- recipe is published in docs/PROOF-OF-PENSION.md and mirrored in
-- ledger-core/src/receipt.rs.
--
-- Chain semantics: receipt.receipt_hash =
--   sha256("pfaengine/proof-receipt/v1|" + tenant_id + "|" + entry_id +
--          "|" + reference + "|" + amount_kobo + "|" +
--          posted_at(RFC3339Nano, UTC) + "|" + prev_hash)
-- where prev_hash is the receipt_hash of the previous receipt FOR THE
-- SAME TENANT (genesis = 64 ASCII zeros). Because every receipt commits
-- to its predecessor, silently deleting or inserting a receipt breaks
-- every subsequent link — the chain is the money-truth trail, so the
-- table is WORM: no UPDATE, no DELETE, ever.
--
-- Idempotency: entry_id is the end-to-end idempotency key (one receipt
-- per journal entry — entry ids are globally unique, cf. ledger_entry
-- PK). Live issuance (event consumer), the at-least-once outbox relay
-- redelivery, and the staff backfill all converge on
-- ON CONFLICT (entry_id) DO NOTHING.
--
-- Grants: pfaengine_app inherits SELECT/INSERT via the ALTER DEFAULT
-- PRIVILEGES established in 0013; WORM enforcement is the trigger, not
-- REVOKE (the writer needs no UPDATE/DELETE at all).
--
-- Idempotent: CREATE TABLE IF NOT EXISTS, CREATE INDEX IF NOT EXISTS,
-- CREATE OR REPLACE FUNCTION, DROP TRIGGER IF EXISTS + CREATE TRIGGER.

CREATE TABLE IF NOT EXISTS proof_receipt (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id    TEXT        NOT NULL,
    entry_id     TEXT        NOT NULL,  -- ledger_entry.id (globally unique)
    reference    TEXT        NOT NULL,
    amount_kobo  BIGINT      NOT NULL CHECK (amount_kobo >= 0),
    currency     TEXT        NOT NULL DEFAULT 'NGN',
    posted_at    TIMESTAMPTZ NOT NULL,
    receipt_hash TEXT        NOT NULL,
    prev_hash    TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One receipt per journal entry (the idempotency key end to end).
CREATE UNIQUE INDEX IF NOT EXISTS proof_receipt_entry_uidx
    ON proof_receipt (entry_id);

-- The per-tenant chain walk is an ordered scan by the identity id.
CREATE INDEX IF NOT EXISTS proof_receipt_tenant_idx
    ON proof_receipt (tenant_id, id);

-- WORM: the hash chain is the money-truth trail — a rewritten or deleted
-- receipt is a broken audit trail. Reuse the house append-only blocker
-- (defined in 0007/0013; recreated here so this migration is
-- self-contained and re-runnable).
CREATE OR REPLACE FUNCTION reject_innovation_mutation() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only (WORM)', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS proof_receipt_worm ON proof_receipt;
CREATE TRIGGER proof_receipt_worm
    BEFORE UPDATE OR DELETE ON proof_receipt
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

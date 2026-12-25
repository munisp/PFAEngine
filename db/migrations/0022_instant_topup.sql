-- 0022_instant_topup.sql — durable instant PPP/VC top-up records
-- (Wave 11 Track A, NFR-10).
--
-- The G9 instant top-up store (internal/contribution/instant.go
-- InstantStore) was in-memory only: a rail settlement webhook for a
-- top-up initiated before a service restart found no record and failed
-- closed with 404 UNKNOWN_REFERENCE — the money then rode the recon
-- fallback until the custodian statement line arrived. This migration
-- adds the instant_topup table so the store writes through and
-- rehydrates on boot (InstantStore.Restore, DB-wins per reference).
--
-- The row mirrors the InstantTopup domain fields one-for-one
-- (created_at = InitiatedAt, reason = FailureReason, settled_at =
-- SettledAt) plus the two persistence anchors the volatile struct never
-- carried: idempotency_key (the member|amount|key replay triple — the
-- route re-derives the same reference from it) and event_id (the last
-- applied settlement event, the webhook replay anchor). session_id is
-- NULL-able: only the NIP rail mints a session id and the current
-- initiation flow does not persist one (reserved for the NIP recon
-- anchor). event_id / reason / settled_at are NULL while PENDING.
--
-- Deliberately NOT a WORM table: this is operational idempotency state
-- (like agent_activity in 0021), not money — the money truth stays in
-- the WORM ledger (ref "instant:{rail-reference}").
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS instant_topup (
    tenant_id        TEXT NOT NULL,
    reference        TEXT NOT NULL,              -- deterministic rail reference; recon + webhook anchor
    member_id        TEXT NOT NULL,
    rail             TEXT NOT NULL,              -- paystack | opay | nip
    session_id       TEXT,                       -- NIP session id; NULL on the other rails
    amount_kobo      BIGINT NOT NULL CHECK (amount_kobo > 0),
    status           TEXT NOT NULL DEFAULT 'PENDING', -- PENDING | CONFIRMED | FAILED
    efcc_reportable  BOOLEAN NOT NULL DEFAULT FALSE,  -- single lodgment >= ₦5m (Jun-2024 VC circular)
    idempotency_key  TEXT NOT NULL DEFAULT '',   -- caller idempotency key ('' = none)
    event_id         TEXT,                       -- last applied settlement event (replay anchor); NULL while PENDING
    reason           TEXT,                       -- rail failure reason on FAILED
    settled_at       TIMESTAMPTZ,                -- terminal transition time; NULL while PENDING
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(), -- InstantTopup.InitiatedAt
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, reference)
);

-- Idempotent initiation: same member + amount + key re-derives the same
-- top-up (the route's in-memory idemKey triple). '' keys are exempt
-- (no key = no replay protection, random reference).
CREATE UNIQUE INDEX IF NOT EXISTS instant_topup_idem_uniq
    ON instant_topup (tenant_id, member_id, amount_kobo, idempotency_key)
    WHERE idempotency_key <> '';

-- Boot rehydration scans per tenant.
CREATE INDEX IF NOT EXISTS instant_topup_tenant_idx
    ON instant_topup (tenant_id, created_at, reference);

COMMENT ON TABLE instant_topup IS
    'G9 instant PPP/VC top-ups (0022). Not WORM: idempotency/audit anchor only; money lives in the WORM ledger (ref instant:{reference}).';

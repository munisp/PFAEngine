-- 0037_mojaloop.sql — Mojaloop DFSP connector: durable transfer records
-- (Wave 18, NFR-10 durability).
--
-- PFAEngine operates as a DFSP participant on a Mojaloop hub via the
-- FSPIOP API (parties / quotes / transfers). The mojaloop engine
-- (internal/mojaloop) kept its transfer ledger in memory: a hub
-- callback (PUT /transfers/{id}) for a payout reserved before a service
-- restart would find no record and fail closed — the reserved kobo
-- would sit on mojaloop-hub-payable until ops reconciled by hand. This
-- migration adds the mojaloop_transfer table so the engine writes
-- through and rehydrates on boot (Engine.Restore, DB-wins per
-- transfer), mirroring the instant_topup convention (0022).
--
-- The row mirrors the mojaloop.Transfer domain fields one-for-one:
-- transfer_id is the hub-scoped FSPIOP transfer UUID; direction is IN
-- (payee side — receive into a member RSA) or OUT (payer side — staff
-- benefit payout); state is the engine lifecycle
-- (RECEIVED | RESERVED | COMMITTED | ABORTED | SETTLED | REVERSED).
-- Money is integer kobo (DA-03); currency is pinned to NGN at the
-- engine layer (fail-closed 400 otherwise) and kept as a column for
-- audit readability.
--
-- Idempotency: (tenant_id, transfer_id) is the primary key — the
-- hub-scoped transfer UUID is the idempotency anchor (a replayed
-- receive/payout re-derives the same key and never double-posts; the
-- ledger reference mojaloop:{in|out}:{transfer_id} is the money-side
-- replay guard).
--
-- Terminal-state WORM: rows are immutable once SETTLED or REVERSED
-- (the two money-final states — settlement and reserve-reversal are
-- both posted to the WORM ledger at transition time). The trigger
-- mirrors the 0013 WORM style (BEFORE UPDATE OR DELETE, row-level,
-- CREATE OR REPLACE FUNCTION + DROP/CREATE TRIGGER, re-appliable);
-- deletes are always rejected, updates to terminal rows are rejected,
-- and the engine's legal-transition guard (store.MojaloopRepo.MarkState
-- UPDATE ... WHERE state = <from>) is the second line of defence.
--
-- Deliberately NOT fully WORM: pre-terminal rows must advance through
-- the state machine (like instant_topup in 0022). The money truth
-- stays in the WORM ledger (refs mojaloop:in:{id},
-- mojaloop:out:{id}[:settle|:reversal]).
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS, CREATE OR REPLACE
-- FUNCTION, DROP TRIGGER IF EXISTS + CREATE TRIGGER.

CREATE TABLE IF NOT EXISTS mojaloop_transfer (
    tenant_id    TEXT NOT NULL,
    transfer_id  TEXT NOT NULL,              -- FSPIOP transfer UUID (hub-scoped idempotency anchor)
    direction    TEXT NOT NULL CHECK (direction IN ('IN','OUT')),
    state        TEXT NOT NULL DEFAULT 'RECEIVED'
                 CHECK (state IN ('RECEIVED','RESERVED','COMMITTED','ABORTED','SETTLED','REVERSED')),
    rsa_pin      TEXT NOT NULL,              -- member RSA PIN (the account anchor: member-rsa:{member})
    amount_kobo  BIGINT NOT NULL CHECK (amount_kobo > 0),
    currency     TEXT NOT NULL DEFAULT 'NGN', -- NGN only (enforced fail-closed in the engine)
    counterparty TEXT NOT NULL DEFAULT '',    -- payer MSISDN (IN) / payee MSISDN (OUT)
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, transfer_id)      -- the idempotency UNIQUE(tenant_id, transfer_id)
);

-- Boot rehydration + tenant status scans.
CREATE INDEX IF NOT EXISTS mojaloop_transfer_tenant_idx
    ON mojaloop_transfer (tenant_id, created_at, transfer_id);

-- Terminal-state WORM (mirrors the 0013 trigger style, state-aware):
-- deletes are always rejected; updates to a terminal row (SETTLED /
-- REVERSED) are rejected; transitions INTO a terminal state are the
-- only mutation a live row may take (guarded by MarkState's
-- UPDATE ... WHERE state = <from> at the repo layer).
CREATE OR REPLACE FUNCTION reject_mojaloop_terminal_mutation() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only (WORM)', TG_TABLE_NAME;
    END IF;
    IF OLD.state IN ('SETTLED','REVERSED') THEN
        RAISE EXCEPTION '% row % is terminal (%) — append-only (WORM)',
            TG_TABLE_NAME, OLD.transfer_id, OLD.state;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS mojaloop_transfer_worm ON mojaloop_transfer;
CREATE TRIGGER mojaloop_transfer_worm
    BEFORE UPDATE OR DELETE ON mojaloop_transfer
    FOR EACH ROW EXECUTE FUNCTION reject_mojaloop_terminal_mutation();

COMMENT ON TABLE mojaloop_transfer IS
    'Mojaloop DFSP transfers (0037). Terminal-state WORM (SETTLED/REVERSED immutable, deletes rejected). Money lives in the WORM ledger (refs mojaloop:in:{id}, mojaloop:out:{id}[:settle|:reversal]); this table is the idempotency + rehydration anchor.';

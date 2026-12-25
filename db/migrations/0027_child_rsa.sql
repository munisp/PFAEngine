-- 0027_child_rsa.sql — Wave 13 Track B: child RSAs + PPP contingent-
-- withdrawal 24-hour payout SLA.
--
-- 1. Child RSAs (under-18 RSAs registered by a parent/guardian):
--    rsa_account gains the guardian linkage — guardian_person_id (the
--    ACTIVE adult member who opened the RSA), guardian_relationship
--    (parent/guardian/...), guardian_consent_ref (the guardian's
--    recorded NDPA consent reference; the Wave-4 consent_record step is
--    NEVER backfilled, so the reference is the durable tie to an
--    explicit consent artefact) — and the is_child flag that drives the
--    under-18 withdrawal block (member.Registry.WithdrawalBlocked).
--    person.dob already exists (0001_init.sql, DATE NOT NULL) and is the
--    DOB source for the under-18 validation — no new person column.
--
-- 2. PPP contingent-withdrawal payout SLA (PenCom officials, Oct 2026):
--    contingent withdrawals must be PAID within 24 hours of request.
--    The micropension withdrawal path had no persistence at all (the
--    engine accounts are in-memory), so this migration creates
--    micropension_withdrawal carrying the SLA clock: requested_at,
--    due_at (= requested_at + 24h, stamped by the engine), paid_at
--    (NULL until the staff MarkPaid route settles it) and breach
--    (latched when a late payment settles; open withdrawals past due_at
--    are live-computed breaches in the SLA report — GET
--    /api/v1/micropension/sla-report — not latched here).
--
-- Money is integer kobo (DA-03). Deliberately NOT a WORM table: this is
-- operational payout state (like instant_topup in 0022), mutated once
-- by the paid settle transition (the repo update is guarded on the
-- stored row still being unpaid, so settled evidence never rewrites).
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS, ADD COLUMN IF NOT
-- EXISTS.

ALTER TABLE rsa_account ADD COLUMN IF NOT EXISTS is_child BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE rsa_account ADD COLUMN IF NOT EXISTS guardian_person_id TEXT REFERENCES person(id);
ALTER TABLE rsa_account ADD COLUMN IF NOT EXISTS guardian_relationship TEXT;
ALTER TABLE rsa_account ADD COLUMN IF NOT EXISTS guardian_consent_ref TEXT;
CREATE INDEX IF NOT EXISTS rsa_account_guardian_idx ON rsa_account (guardian_person_id);

CREATE TABLE IF NOT EXISTS micropension_withdrawal (
    id              TEXT PRIMARY KEY,            -- <person_id>-cw-<n> (engine-minted)
    tenant_id       TEXT NOT NULL,
    person_id       TEXT NOT NULL REFERENCES person(id),
    amount_kobo     BIGINT NOT NULL CHECK (amount_kobo > 0),
    requested_at    TIMESTAMPTZ NOT NULL,
    due_at          TIMESTAMPTZ NOT NULL,        -- requested_at + 24h SLA deadline
    paid_at         TIMESTAMPTZ,                 -- NULL = payout still open
    breach          BOOLEAN NOT NULL DEFAULT FALSE, -- latched on LATE settle only
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (due_at = requested_at + INTERVAL '24 hours')
);
CREATE INDEX IF NOT EXISTS micropension_withdrawal_tenant_idx ON micropension_withdrawal (tenant_id, requested_at);
CREATE INDEX IF NOT EXISTS micropension_withdrawal_open_idx ON micropension_withdrawal (tenant_id, due_at) WHERE paid_at IS NULL;

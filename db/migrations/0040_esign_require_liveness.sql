-- 0040_esign_require_liveness.sql — Wave 20 (Track B): persist the
-- high-assurance flag on e-sign sessions.
--
-- A session created with require_liveness=true is a liveness-PAIRED
-- ceremony: the sign route demands a valid liveness pairing ticket
-- (internal/liveness.Pairing, action_type "esign", action_ref = session
-- id) in addition to the OTP. The flag MUST be durable: esign.Engine
-- Restore is DB-wins per tenant, so an in-memory-only flag would silently
-- downgrade the requirement after a restart (fail-open). Persisting it
-- keeps the restored projection exactly as protective as the live one.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS.

ALTER TABLE esign_session
    ADD COLUMN IF NOT EXISTS require_liveness BOOLEAN NOT NULL DEFAULT FALSE;

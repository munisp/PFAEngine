-- 0038_mojaloop_condition.sql — persist the ILP condition/fulfil on
-- mojaloop_transfer (Wave 19, NFR-10 follow-up).
--
-- 0037 deliberately did NOT persist the ILP material: the condition was
-- kept in memory only, so hub-mode fulfil verification
-- (mojaloop.HashFulfilVerifier, fail-closed) worked only while the
-- transfer lived in the engine's in-memory map. A restart between a
-- transfer's creation and its fulfil callback restored the row WITHOUT
-- the condition, and the fail-closed verifier then rejected every
-- fulfil with "no ILP condition on record" — the money could not settle
-- without manual ops reconciliation. This migration widens the row so
-- the condition recorded at transfer creation (payee receive) and the
-- fulfil observed at settlement survive restarts:
--
--   - ilp_condition — the ILP condition (base64url sha256 preimage hash)
--     carried by POST /transfers at creation. NULL on pre-0038 rows:
--     readers fall back to the in-memory condition (Restore keeps an
--     existing in-memory condition when the DB row has none), so legacy
--     rows keep their pre-0038 meaning.
--   - ilp_fulfil — the ILP fulfilment observed at commit (IN) or at the
--     hub's PUT /transfers/{id} settle callback (OUT). Audit material
--     only — the money evidence stays the WORM ledger posting; NULL on
--     pre-0038 rows.
--
-- Both columns are nullable text (no default) exactly like the 0023
-- widening style: NULL unambiguously marks pre-migration rows. The
-- terminal-state WORM trigger is unaffected — condition/fulfil are
-- written only while the row is non-terminal (creation / pre-settle
-- upsert), and the repo's guarded Upsert never mutates terminal rows.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS.

ALTER TABLE mojaloop_transfer
    ADD COLUMN IF NOT EXISTS ilp_condition TEXT, -- NULL = pre-0038 row: fall back to the in-memory condition
    ADD COLUMN IF NOT EXISTS ilp_fulfil TEXT;    -- NULL = pre-0038 row / not yet fulfilled

COMMENT ON COLUMN mojaloop_transfer.ilp_condition IS
    'ILP condition (base64url sha256) recorded at transfer creation; hub-mode fulfil verification reads this. NULL on pre-0038 rows means fall back to the in-memory condition (legacy).';
COMMENT ON COLUMN mojaloop_transfer.ilp_fulfil IS
    'ILP fulfilment observed at commit (IN) or settle callback (OUT); audit only — the WORM ledger stays the money truth. NULL until fulfilled.';

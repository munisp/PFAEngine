-- 0036_tb_account_map.sql — Wave 16 Track A: TigerBeetle account map
-- (internal/tbledger + internal/store.TBAccountMapRepo).
--
-- Context: Wave 16 adopts TigerBeetle as the ledger HOT PATH while the
-- Postgres journal (0013 WORM ledger_entry/ledger_posting) becomes the
-- shadow/backup (dual-write switch is Wave 16 Track B; adoption is
-- gated by AC-05, internal/tbgate — Postgres remains the default ledger
-- until all six capabilities pass with evidence, docs/TRACEABILITY.md).
-- Every PFAEngine ledger account maps deterministically onto a
-- TigerBeetle account: the u128 TB account id is the first 16 bytes of
-- sha256("pfaengine/tb-account/v1|" || tenant_id || "|" || account_id)
-- (see internal/tbledger/mapping.go for the full derivation and the
-- collision model). The derivation is deterministic, so this table is
-- NOT needed to resolve account_id -> tb_id; it exists as:
--
--   1. the REVERSE lookup (tb_id -> account_id) the parity job
--      (AC-05 ledger-replay-parity) and ops tooling use to decode TB
--      transfer history back into our account namespace, and
--   2. the collision registry: a sha256-128 collision would surface as
--      a unique-key violation on (tenant_id, tb_id) at write-through
--      time instead of silently merging two accounts' money.
--
-- The write-through is best-effort by design (persist.OnError, never
-- fatal on the hot path); rows are re-derivable and re-persistable on
-- any account open.
--
--   tb_account_map  one row per (tenant_id, account_id): the derived
--                   TB identifiers (tb_id = 32-char lowercase hex of
--                   the raw little-endian u128 bytes, matching
--                   tb.Uint128.Bytes()), the TB ledger code (currency:
--                   1=NGN, 2=USD) and the ISO currency for readability.

CREATE TABLE IF NOT EXISTS tb_account_map (
    tenant_id  text        NOT NULL,
    account_id text        NOT NULL,
    tb_id      text        NOT NULL,  -- hex of the 16 raw u128 bytes (little-endian layout)
    tb_ledger  integer     NOT NULL,  -- TB ledger code: 1=NGN, 2=USD (currency is the TB ledger)
    currency   text        NOT NULL,  -- ISO 4217: NGN | USD (amounts are integer minor units)
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, account_id),
    CONSTRAINT tb_account_map_tb_id_unique UNIQUE (tenant_id, tb_id)
);

CREATE INDEX IF NOT EXISTS tb_account_map_tb_id_idx
    ON tb_account_map (tenant_id, tb_id);

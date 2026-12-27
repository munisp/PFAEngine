-- 0043_unit_holding_snapshot.sql — Wave 29 (docs/ANALYTICS.md gap #5):
-- unit_holding is a current-state table with no history, so historical
-- AUM used *current* units x *historical* NAV (flagged in
-- analytics/models/silver/05_funds_nav.sql). This migration adds
-- unit_holding_snapshot: an append-only (WORM), as-of-date copy of unit
-- positions, plus an honest one-time backfill derived from contribution
-- and benefit-claim history.
--
-- Sources (source column):
--   'nav'      — written going forward by the fund-pricing NAV path
--                (internal/funds PublishNAV -> store.HoldingSnapshotRepo):
--                every NAV publication snapshots the tenant's current
--                holdings at the NAV date. Same-day re-publication keeps
--                the FIRST snapshot (ON CONFLICT DO NOTHING + WORM);
--                corrections are new as-of dates, never edits.
--   'backfill' — derived below from the WORM contribution ledger and
--                decided benefit claims, unitized at the fund NAV in
--                effect on the cash date. Rows that cannot be derived
--                (no NAV at/before the cash date, contribution not
--                matched to an RSA, claims of non-retirement type) are
--                simply ABSENT — no fabrication. Where a 'nav' snapshot
--                already exists for the same (tenant, fund, member, date)
--                it wins (ON CONFLICT DO NOTHING), because the NAV-path
--                snapshot is authoritative over the derivation.
--
-- Conventions: integer money/units (kobo, 8-decimal units — DA-03),
-- tenant-scoped composite PK, WORM (reject trigger + REVOKE from
-- pfaengine_app, same pattern as 0013), idempotent (IF NOT EXISTS /
-- CREATE OR REPLACE / DROP IF EXISTS / ON CONFLICT DO NOTHING — safe to
-- re-apply).

CREATE TABLE IF NOT EXISTS unit_holding_snapshot (
    tenant_id   TEXT NOT NULL,
    member_id   TEXT NOT NULL,                  -- rsa_account.id (the RSA is the member account)
    fund_id     TEXT NOT NULL REFERENCES fund(id),
    units_raw   BIGINT NOT NULL DEFAULT 0,      -- 1e8 = 1 unit (DA-03)
    as_of_date  DATE NOT NULL,
    source      TEXT NOT NULL CHECK (source IN ('nav', 'backfill')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, fund_id, member_id, as_of_date)
);

-- AUM lookup path: all member positions of one fund as of a date.
CREATE INDEX IF NOT EXISTS idx_unit_holding_snapshot_fund_date
    ON unit_holding_snapshot (tenant_id, fund_id, as_of_date);

COMMENT ON TABLE unit_holding_snapshot IS
    'Append-only (WORM) as-of-date unit-holding snapshots (0043, docs/ANALYTICS.md gap #5). source=nav: written by the fund-pricing NAV path going forward. source=backfill: derived from contribution/benefit-claim history unitized at the cash-date NAV; underivable rows are absent by design. Same-day first-write-wins (ON CONFLICT DO NOTHING); corrections are new as-of dates.';

-- WORM trigger (reuses the platform append-only blocker; CREATE OR
-- REPLACE keeps this file self-contained if applied standalone, same as
-- 0013).
CREATE OR REPLACE FUNCTION reject_innovation_mutation() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only (WORM)', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS unit_holding_snapshot_worm ON unit_holding_snapshot;
CREATE TRIGGER unit_holding_snapshot_worm
    BEFORE UPDATE OR DELETE ON unit_holding_snapshot
    FOR EACH ROW EXECUTE FUNCTION reject_innovation_mutation();

-- Match the 0013 role posture: the app role may append snapshots but may
-- never edit them (defence in depth behind the trigger). Guarded so the
-- migration also applies where the role has not been bootstrapped.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_app') THEN
        EXECUTE 'REVOKE UPDATE, DELETE ON unit_holding_snapshot FROM pfaengine_app';
    END IF;
END
$$;

-- --- honest backfill (source='backfill') --------------------------------------
-- Derive historical holdings from the WORM cash history:
--   buys  — contribution rows joined to their RSA and unitized at the
--           latest fund NAV at/before the contribution date. A
--           contribution whose fund has no NAV at/before its date cannot
--           be unitized honestly and is skipped (row absent).
--   sells — decided (APPROVED/PAID) RETIREMENT benefit claims unitized at
--           the latest NAV at/before the decision date (same skip rule).
-- The per-member cumulative position is snapshotted at every cash-event
-- date. This is a DERIVATION, not a replay of the real unitization
-- engine: actual unitization may lag cash posting, so backfill rows are
-- marked source='backfill' and the gold AUM model keeps them distinct
-- from authoritative 'nav' snapshots.
INSERT INTO unit_holding_snapshot
    (tenant_id, member_id, fund_id, units_raw, as_of_date, source)
WITH legs AS (
    SELECT
        c.tenant_id,
        r.id                                        AS member_id,
        r.fund_id,
        CAST(c.created_at AS DATE)                  AS event_date,
        ((c.employee_kobo + c.employer_kobo + c.voluntary_kobo)::numeric
            * 100000000 / nav.price_kobo)::bigint   AS delta_units
    FROM contribution c
    JOIN rsa_account r
      ON r.tenant_id = c.tenant_id AND r.pin = c.rsa_pin
    JOIN LATERAL (
        SELECT fp.price_kobo
        FROM fund_price fp
        WHERE fp.fund_id = r.fund_id
          AND fp.price_date <= CAST(c.created_at AS DATE)
          AND fp.price_kobo > 0
        ORDER BY fp.price_date DESC
        LIMIT 1
    ) nav ON TRUE
    UNION ALL
    SELECT
        b.tenant_id,
        b.rsa_id,
        r.fund_id,
        CAST(COALESCE(b.decided_at, b.submitted_at) AS DATE),
        -((b.amount_kobo)::numeric
            * 100000000 / nav.price_kobo)::bigint
    FROM benefit_claim b
    JOIN rsa_account r
      ON r.tenant_id = b.tenant_id AND r.id = b.rsa_id
    JOIN LATERAL (
        SELECT fp.price_kobo
        FROM fund_price fp
        WHERE fp.fund_id = r.fund_id
          AND fp.price_date <= CAST(COALESCE(b.decided_at, b.submitted_at) AS DATE)
          AND fp.price_kobo > 0
        ORDER BY fp.price_date DESC
        LIMIT 1
    ) nav ON TRUE
    WHERE b.state IN ('APPROVED', 'PAID')
      AND upper(b.type) LIKE '%RETIRE%'
),
positions AS (
    SELECT
        tenant_id, member_id, fund_id, event_date,
        sum(delta_units) OVER (
            PARTITION BY tenant_id, member_id, fund_id
            ORDER BY event_date
            ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
        ) AS units_raw
    FROM legs
)
SELECT tenant_id, member_id, fund_id, units_raw, event_date, 'backfill'
FROM positions
WHERE units_raw <> 0
ON CONFLICT (tenant_id, fund_id, member_id, as_of_date) DO NOTHING;

-- silver_funds_nav: daily NAV per fund joined to unit holdings, tenant-
-- scoped. AUM math: units_raw is a bigint with 8 implied decimals
-- (1e8 = 1 unit, DA-03) and price_kobo is integer kobo per unit, so
-- aum_kobo = units_raw * price_kobo / 1e8. Computed in HUGEINT to avoid
-- bigint overflow, then cast back to BIGINT kobo.
--
-- Holdings history (db/migrations/0043, docs/ANALYTICS.md gap #5):
-- unit_holding_snapshot carries append-only as-of-date positions
-- (source='nav' going forward, source='backfill' for the derivation).
-- For each price_date the model uses the LATEST snapshot per member at or
-- before that date (point-in-time join). Funds/dates with no snapshot
-- coverage fall back to the current-state unit_holding table — the old
-- "current units x historical NAV" approximation — and are explicitly
-- flagged data_quality='approx_current_units'; snapshot-backed rows are
-- flagged 'snapshot'. The flag flows to gold_fund_aum_daily so the
-- approximation is visible, never silent.
CREATE OR REPLACE TABLE silver_funds_nav AS
WITH funds AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (PARTITION BY id ORDER BY dt DESC) AS rn
        FROM read_parquet('{{LAKE}}/bronze/fund/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
prices AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (
            PARTITION BY fund_id, price_date ORDER BY dt DESC) AS rn
        FROM read_parquet('{{LAKE}}/bronze/fund_price/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
holdings AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (
            PARTITION BY rsa_id, fund_id ORDER BY dt DESC) AS rn
        FROM read_parquet('{{LAKE}}/bronze/unit_holding/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
current_units AS (
    SELECT fund_id, sum(units_raw)::HUGEINT AS units_raw
    FROM holdings GROUP BY fund_id
),
snapshots AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (
            PARTITION BY tenant_id, fund_id, member_id, as_of_date
            ORDER BY dt DESC) AS rn
        FROM read_parquet('{{LAKE}}/bronze/unit_holding_snapshot/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
-- Latest snapshot per member as of each price date (point-in-time), then
-- summed to fund-level units for that date.
hist_units AS (
    SELECT fund_id, price_date, sum(units_raw)::HUGEINT AS units_raw
    FROM (
        SELECT p.fund_id, p.price_date, s.tenant_id, s.member_id, s.units_raw,
               row_number() OVER (
                   PARTITION BY p.fund_id, p.price_date, s.tenant_id, s.member_id
                   ORDER BY s.as_of_date DESC) AS rn
        FROM (SELECT DISTINCT fund_id, price_date FROM prices) p
        JOIN snapshots s
          ON s.fund_id = p.fund_id AND s.as_of_date <= p.price_date
    ) WHERE rn = 1
    GROUP BY fund_id, price_date
)
SELECT
    f.id                                        AS fund_id,
    f.tenant_id                                 AS tenant_id,
    f.name                                      AS fund_name,
    p.price_date                                AS price_date,
    p.price_kobo                                AS price_kobo,
    COALESCE(h.units_raw, cu.units_raw, 0)::BIGINT  AS units_raw,
    ((COALESCE(h.units_raw, cu.units_raw, 0) * p.price_kobo::HUGEINT)
        / 100000000)::BIGINT                    AS aum_kobo,
    CASE WHEN h.units_raw IS NOT NULL
         THEN 'snapshot'
         ELSE 'approx_current_units'
    END                                         AS data_quality
FROM prices p
JOIN funds f            ON f.id = p.fund_id
LEFT JOIN hist_units h  ON h.fund_id = p.fund_id AND h.price_date = p.price_date
LEFT JOIN current_units cu ON cu.fund_id = p.fund_id;

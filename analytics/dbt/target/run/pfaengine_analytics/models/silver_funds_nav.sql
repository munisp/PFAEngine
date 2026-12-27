
    

    create  table
      "dbt-scratch2"."main"."silver_funds_nav__dbt_tmp"
  
    
    as (
      -- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.


WITH funds AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (PARTITION BY id ORDER BY dt DESC) AS rn
        FROM read_parquet('/tmp/w31-lake/bronze/fund/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
prices AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (
            PARTITION BY fund_id, price_date ORDER BY dt DESC) AS rn
        FROM read_parquet('/tmp/w31-lake/bronze/fund_price/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
holdings AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (
            PARTITION BY rsa_id, fund_id ORDER BY dt DESC) AS rn
        FROM read_parquet('/tmp/w31-lake/bronze/unit_holding/dt=*/*.parquet',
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
        FROM read_parquet('/tmp/w31-lake/bronze/unit_holding_snapshot/dt=*/*.parquet',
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
LEFT JOIN current_units cu ON cu.fund_id = p.fund_id
    );
    
  
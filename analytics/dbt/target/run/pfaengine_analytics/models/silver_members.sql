
    

    create  table
      "dbt-scratch2"."main"."silver_members__dbt_tmp"
  
    
    as (
      -- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.


WITH rsa AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (PARTITION BY id ORDER BY dt DESC, opened_at DESC) AS rn
        FROM read_parquet('/tmp/w31-lake/bronze/rsa_account/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
person AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (PARTITION BY id ORDER BY dt DESC) AS rn
        FROM read_parquet('/tmp/w31-lake/bronze/person/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
),
registry AS (
    SELECT * EXCLUDE (rn) FROM (
        SELECT *, row_number() OVER (PARTITION BY tenant_id, pin ORDER BY dt DESC) AS rn
        FROM read_parquet('/tmp/w31-lake/bronze/member/dt=*/*.parquet',
                          hive_partitioning = 1, union_by_name = true)
    ) WHERE rn = 1
)
SELECT
    r.id                                        AS rsa_id,
    r.tenant_id                                 AS tenant_id,
    r.pin                                       AS rsa_pin,
    COALESCE(p.full_name, '')                   AS full_name,
    p.dob                                       AS dob,
    date_diff('year', p.dob, current_date)      AS age_years,
    p.category                                  AS person_category,
    r.fund_id                                   AS fund_id,
    r.status                                    AS rsa_status,
    r.pin_status                                AS pin_status,
    reg.status                                  AS registry_status,
    r.contrib_rate_pct                          AS contrib_rate_pct,
    CAST(r.opened_at AS DATE)                   AS opened_date,
    r.opened_at                                 AS opened_at
FROM rsa r
LEFT JOIN person p   ON p.id = r.person_id
LEFT JOIN registry reg ON reg.tenant_id = r.tenant_id AND reg.pin = r.pin
    );
    
  
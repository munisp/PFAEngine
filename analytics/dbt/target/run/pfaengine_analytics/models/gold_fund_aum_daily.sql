
    

    create  table
      "dbt-scratch2"."main"."gold_fund_aum_daily__dbt_tmp"
  
    
    as (
      -- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.


SELECT
    price_date                                  AS dt,
    tenant_id,
    fund_id,
    fund_name,
    price_kobo,
    units_raw,
    aum_kobo,
    data_quality,
    sum(aum_kobo) OVER (PARTITION BY tenant_id, price_date)::BIGINT
                                                AS total_aum_kobo
FROM "dbt-scratch2"."main"."silver_funds_nav"
ORDER BY dt, fund_id
    );
    
  
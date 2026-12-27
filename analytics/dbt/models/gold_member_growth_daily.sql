-- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.
{{ config(materialized='table') }}

WITH daily AS (
    SELECT
        tenant_id,
        opened_date                     AS dt,
        count(*)                        AS new_members,
        count(*) FILTER (rsa_status = 'ACTIVE')   AS new_active_members
    FROM {{ ref('silver_members') }}
    WHERE opened_date IS NOT NULL
    GROUP BY tenant_id, opened_date
)
SELECT
    tenant_id,
    dt,
    new_members,
    new_active_members,
    sum(new_members)        OVER (PARTITION BY tenant_id ORDER BY dt)
                                                AS total_members,
    sum(new_active_members) OVER (PARTITION BY tenant_id ORDER BY dt)
                                                AS total_active_members
FROM daily
ORDER BY tenant_id, dt

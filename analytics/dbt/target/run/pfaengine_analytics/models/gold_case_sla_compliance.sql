
    

    create  table
      "dbt-scratch2"."main"."gold_case_sla_compliance__dbt_tmp"
  
    
    as (
      -- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.


SELECT
    tenant_id,
    created_month                               AS month,
    case_type,
    queue,
    count(*)                                    AS total_cases,
    count(*) FILTER (is_open)                   AS open_cases,
    count(*) FILTER (is_resolved)               AS resolved_cases,
    count(*) FILTER (sla_breached)              AS breached_cases,
    round(10000.0 * (1.0 - count(*) FILTER (sla_breached) / count(*)))::BIGINT
                                                AS sla_compliance_bps,
    avg(resolution_hours)                       AS avg_resolution_hours
FROM "dbt-scratch2"."main"."silver_cases"
WHERE created_month IS NOT NULL
GROUP BY 1, 2, 3, 4
ORDER BY 1, 2, 3, 4
    );
    
  
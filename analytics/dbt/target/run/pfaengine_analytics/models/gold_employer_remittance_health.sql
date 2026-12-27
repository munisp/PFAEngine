
    

    create  table
      "dbt-scratch2"."main"."gold_employer_remittance_health__dbt_tmp"
  
    
    as (
      -- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.


WITH contrib AS (
    SELECT
        employer_id,
        count(DISTINCT contribution_month)          AS months_remitted,
        sum(gross_kobo)::BIGINT                     AS total_remitted_kobo,
        max(contribution_date)                      AS last_contribution_date
    FROM "dbt-scratch2"."main"."silver_contributions"
    WHERE employer_id IS NOT NULL
    GROUP BY employer_id
)
SELECT
    e.employer_id                                   AS employer_id,
    e.tenant_id                                     AS tenant_id,
    e.employer_name                                 AS employer_name,
    e.rc_number                                     AS rc_number,
    e.compliance_state                              AS compliance_state,
    e.schedules_total                               AS schedules_total,
    e.schedules_posted                              AS schedules_posted,
    CASE WHEN e.schedules_total > 0
         THEN round(10000.0 * e.schedules_posted / e.schedules_total)::BIGINT
    END                                             AS schedule_posted_bps,
    COALESCE(c.months_remitted, 0)                  AS months_remitted,
    COALESCE(c.total_remitted_kobo, 0)              AS total_remitted_kobo,
    c.last_contribution_date                        AS last_contribution_date,
    e.last_posted_at                                AS last_posted_at,
    CASE
        WHEN e.schedules_total = 0 THEN 'DEFAULTING'
        WHEN e.schedules_posted * 5 >= e.schedules_total * 4 THEN 'HEALTHY'
        WHEN e.schedules_posted * 5 >= e.schedules_total * 2 THEN 'WATCH'
        ELSE 'DEFAULTING'
    END                                             AS remittance_health
FROM "dbt-scratch2"."main"."silver_employers" e
LEFT JOIN contrib c ON c.employer_id = e.employer_id
ORDER BY total_remitted_kobo DESC
    );
    
  
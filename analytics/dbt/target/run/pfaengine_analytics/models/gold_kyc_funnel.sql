
    

    create  table
      "dbt-scratch2"."main"."gold_kyc_funnel__dbt_tmp"
  
    
    as (
      -- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.


WITH s AS (SELECT * FROM "dbt-scratch2"."main"."silver_kyc_sessions"),
tenants AS (SELECT DISTINCT tenant_id FROM s),
stages(stage_order, stage) AS (VALUES
    (1, 'started'), (2, 'identity_verified'), (3, 'biometric_passed'),
    (4, 'decided'), (5, 'auto_approved'), (6, 'manual_review'),
    (7, 'rejected')),
counts AS (
    SELECT tenant_id, 1 AS stage_order, count(*) AS sessions FROM s
    GROUP BY tenant_id
    UNION ALL
    SELECT tenant_id, 2, count(*) FROM s
    WHERE nin_verified OR bvn_verified GROUP BY tenant_id
    UNION ALL
    SELECT tenant_id, 3, count(*) FROM s
    WHERE liveness_score IS NOT NULL GROUP BY tenant_id
    UNION ALL
    SELECT tenant_id, 4, count(*) FROM s
    WHERE state = 'DECIDED' GROUP BY tenant_id
    UNION ALL
    SELECT tenant_id, 5, count(*) FROM s
    WHERE decision = 'AUTO_APPROVE' GROUP BY tenant_id
    UNION ALL
    SELECT tenant_id, 6, count(*) FROM s
    WHERE decision = 'MANUAL_REVIEW' GROUP BY tenant_id
    UNION ALL
    SELECT tenant_id, 7, count(*) FROM s
    WHERE decision = 'REJECT' GROUP BY tenant_id
)
SELECT
    t.tenant_id,
    st.stage_order,
    st.stage,
    COALESCE(c.sessions, 0)                 AS sessions
FROM tenants t
CROSS JOIN stages st
LEFT JOIN counts c
       ON c.tenant_id = t.tenant_id AND c.stage_order = st.stage_order
ORDER BY t.tenant_id, st.stage_order
    );
    
  
-- gold_kyc_funnel: cumulative conversion through the eKYC state machine,
-- per tenant (gap #7). One row per tenant per funnel stage with an
-- explicit ordering for dashboards (every tenant gets all seven rows;
-- stages nobody reached are 0):
--   1 started   — any session created
--   2 identity  — NIN or BVN verified
--   3 biometric — liveness passed (score present)
--   4 decided   — reached DECIDED state
--   5 approved  — decision AUTO_APPROVE
--   6 manual    — routed to MANUAL_REVIEW (ops queue)
--   7 rejected  — decision REJECT
-- Counts are cumulative stage pass-throughs (a decided session also
-- counts at stages 1-3 if it cleared them), which is what a funnel chart
-- expects.
CREATE OR REPLACE TABLE gold_kyc_funnel AS
WITH s AS (SELECT * FROM silver_kyc_sessions),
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
ORDER BY t.tenant_id, st.stage_order;

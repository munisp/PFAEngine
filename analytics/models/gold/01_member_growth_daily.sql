-- gold_member_growth_daily: daily new-member acquisitions with cumulative
-- book size, per tenant (gap #7: the platform view is the cross-tenant
-- aggregation in analytics-svc / BI, not a '*' row here — one grain, no
-- double counting). Grain: one row per tenant per calendar day that had
-- >= 1 account opening; cumulative totals are per tenant.
CREATE OR REPLACE TABLE gold_member_growth_daily AS
WITH daily AS (
    SELECT
        tenant_id,
        opened_date                     AS dt,
        count(*)                        AS new_members,
        count(*) FILTER (rsa_status = 'ACTIVE')   AS new_active_members
    FROM silver_members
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
ORDER BY tenant_id, dt;

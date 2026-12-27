-- gold_fund_aum_daily: AUM per tenant per fund per NAV date. Amounts
-- integer kobo; see silver_funds_nav header for the units*NAV math.
-- data_quality is carried through from silver_funds_nav:
--   'snapshot'             — units come from unit_holding_snapshot (0043),
--                            the honest point-in-time position
--   'approx_current_units' — no snapshot coverage for this fund/date, so
--                            CURRENT units are used with the historical
--                            NAV (the pre-0043 approximation, kept visible
--                            rather than silent)
-- total_aum_kobo is per tenant per date (tenant scoping, gap #7).
CREATE OR REPLACE TABLE gold_fund_aum_daily AS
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
FROM silver_funds_nav
ORDER BY dt, fund_id;

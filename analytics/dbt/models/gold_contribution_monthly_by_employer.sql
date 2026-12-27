-- GENERATED from analytics/models — regenerate with
-- analytics/dbt/prepare_models.py; do not edit by hand.
{{ config(materialized='table') }}

SELECT
    c.tenant_id                                 AS tenant_id,
    COALESCE(c.employer_id, '(unattributed)')   AS employer_id,
    COALESCE(e.employer_name, '(unattributed)') AS employer_name,
    c.contribution_month                        AS month,
    count(*)                                    AS contributions,
    count(DISTINCT c.rsa_pin)                   AS distinct_members,
    sum(c.gross_kobo)::BIGINT                   AS gross_kobo,
    sum(c.employee_kobo)::BIGINT                AS employee_kobo,
    sum(c.employer_kobo)::BIGINT                AS employer_kobo,
    sum(c.voluntary_kobo)::BIGINT               AS voluntary_kobo
FROM {{ ref('silver_contributions') }} c
LEFT JOIN {{ ref('silver_employers') }} e ON e.employer_id = c.employer_id
WHERE c.contribution_month IS NOT NULL
GROUP BY 1, 2, 3, 4
ORDER BY 1, 4, 2

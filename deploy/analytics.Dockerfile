# Analytics lakehouse runner image: extract (Postgres -> bronze parquet),
# DuckDB silver/gold build, export gold -> Postgres `analytics` schema.
# One-shot job: docker compose run analytics-run (or cron — see
# docs/ANALYTICS.md refresh cadence).
FROM python:3.12-slim

WORKDIR /app
COPY analytics/requirements.txt /app/analytics/requirements.txt
RUN pip install --no-cache-dir -r analytics/requirements.txt
COPY analytics/ /app/analytics/
COPY db/migrations/ /app/db/migrations/
ENV PYTHONPATH=/app/analytics \
    LAKE_DIR=/lake
WORKDIR /app/analytics
# DSNs arrive via env: ANALYTICS_READ_DATABASE_URL (pfaengine_read,
# SELECT-only extract) and ANALYTICS_DATABASE_URL (pfaengine_analytics,
# gold export) — least-privilege split, db/migrations/0016. DATABASE_URL
# is the dev fallback for both.
CMD ["python", "run.py", "--lake", "/lake"]

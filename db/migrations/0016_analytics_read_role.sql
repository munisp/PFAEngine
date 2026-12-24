-- 0016_analytics_read_role.sql — least-privilege analytics roles.
--
-- analytics/run.py previously connected with the postgres superuser DSN
-- for both the bronze extract (SELECT-only over the operational tables)
-- and the gold export (CREATE SCHEMA / DROP+CREATE TABLE in the
-- `analytics` schema). This migration creates two least-privilege roles
-- so the pipeline runs without superuser:
--
--   pfaengine_read       LOGIN, SELECT on every public table (bronze
--                        extract source) + SELECT on the analytics schema
--                        (Grafana / analytics-svc / BI readers).
--   pfaengine_analytics  LOGIN, the gold-export writer: CREATE on the
--                        database (CREATE SCHEMA IF NOT EXISTS) +
--                        USAGE, CREATE on schema analytics. It owns the
--                        gold tables it creates.
--
-- Like 0013, roles are created WITHOUT passwords (fail-closed — a role
-- with no password cannot log in). Set them once via ALTER ROLE ...
-- PASSWORD per docs/RUNBOOK-DB.md ("First-time setup"), then point
-- analytics/run.py at them: extract uses ANALYTICS_READ_DATABASE_URL
-- (pfaengine_read), the export uses ANALYTICS_DATABASE_URL
-- (pfaengine_analytics). Default privileges keep future tables readable
-- by the right role automatically.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_read') THEN
        CREATE ROLE pfaengine_read LOGIN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pfaengine_analytics') THEN
        CREATE ROLE pfaengine_analytics LOGIN;
    END IF;
END
$$;

COMMENT ON ROLE pfaengine_read IS
    'Analytics reader (0016): SELECT-only over the public operational schema (bronze extract) and the analytics gold schema (Grafana/analytics-svc/BI). No writes, no DDL.';
COMMENT ON ROLE pfaengine_analytics IS
    'Analytics export writer (0016): CREATE/USAGE on schema analytics only; owns and refreshes the gold tables it exports. No access to the public schema.';

DO $$
BEGIN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO pfaengine_read', current_database());
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO pfaengine_analytics', current_database());
END
$$;

-- --- pfaengine_read: extract source (public) -------------------------------
-- extract_full.py enumerates every table in db/migrations/*.sql, so the
-- grant is schema-wide; default privileges extend it to tables added by
-- future migrations (created by the postgres superuser).
GRANT USAGE ON SCHEMA public TO pfaengine_read;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO pfaengine_read;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public
    GRANT SELECT ON TABLES TO pfaengine_read;

-- --- analytics schema: export target ---------------------------------------
CREATE SCHEMA IF NOT EXISTS analytics;

-- CREATE on the database keeps `CREATE SCHEMA IF NOT EXISTS analytics`
-- working for the export role even on a freshly restored cluster where
-- the schema was dropped.
DO $$
BEGIN
    EXECUTE format('GRANT CREATE ON DATABASE %I TO pfaengine_analytics', current_database());
END
$$;
GRANT USAGE, CREATE ON SCHEMA analytics TO pfaengine_analytics;

-- --- BI readers over the gold tables ---------------------------------------
GRANT USAGE ON SCHEMA analytics TO pfaengine_read;
GRANT SELECT ON ALL TABLES IN SCHEMA analytics TO pfaengine_read;
-- Gold tables created by the export role stay readable automatically.
ALTER DEFAULT PRIVILEGES FOR ROLE pfaengine_analytics IN SCHEMA analytics
    GRANT SELECT ON TABLES TO pfaengine_read;

-- NOTE for clusters that already exported gold tables as the postgres
-- superuser: those tables are owned by postgres and the export role
-- cannot DROP/CREATE over them. One-time fix as superuser:
--   REASSIGN OWNED BY postgres TO pfaengine_analytics  -- too broad; prefer:
--   DROP SCHEMA analytics CASCADE;                     -- next export recreates it
-- (analytics gold tables are derived artifacts — safe to rebuild).

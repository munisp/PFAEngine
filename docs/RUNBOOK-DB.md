# PFAEngine — Database Runbook (roles, WORM, rotation)

This runbook operationalises the database-layer controls shipped in
`db/migrations/0013_worm_ledger.sql`: the Postgres role model, first-time
setup, credential rotation, WORM correction semantics, and trigger
verification. It is aimed at ops engineers running the PenCom-regulated
platform (SC-02 / NFR-05 / FR-302 / FR-306).

## Role model

| Role | Type | Used by | Privileges |
|---|---|---|---|
| `postgres` | SUPERUSER | `cmd/migrate` (DDL), analytics-run (`CREATE SCHEMA analytics`), DBA break-glass | Full. Retained for DDL only — never used by request-serving services. |
| `pfaengine_app` | LOGIN | All Go service DSNs in `deploy/docker-compose.yml` | `USAGE` on schema `public`; `SELECT, INSERT, UPDATE, DELETE` on all existing tables **except** the five WORM tables (`SELECT, INSERT` only); `USAGE, SELECT` on sequences; matching `ALTER DEFAULT PRIVILEGES` for future tables. |
| `pfaengine_replication` | LOGIN REPLICATION | Debezium Postgres source connector (pgoutput, publication `pfaengine_pub` from 0011) | `SELECT` on the twelve published tables only. |
| `pfaengine_read` | LOGIN | analytics/run.py bronze extract (`ANALYTICS_READ_DATABASE_URL`), analytics-svc, Grafana datasource (0016) | `SELECT` on all tables in schema `public` (extract enumerates every migration table) and on the gold tables in schema `analytics`; no writes, no DDL; matching `ALTER DEFAULT PRIVILEGES` for future tables. |
| `pfaengine_analytics` | LOGIN | analytics/run.py gold export (`ANALYTICS_DATABASE_URL`) (0016) | `CREATE` on the database (`CREATE SCHEMA IF NOT EXISTS`) + `USAGE, CREATE` on schema `analytics`; owns the gold tables it exports. **No access to the `public` schema.** |

Design notes:

- **Why triggers and not just grants?** `REVOKE ... FROM PUBLIC` never binds
  the table owner, and previously every service connected as the `postgres`
  superuser (the owner) — the REVOKE was void. `BEFORE UPDATE OR DELETE`
  row triggers fire for *every* role, owner and superuser included, so
  WORM enforcement no longer depends on which credential is used. The
  grants on `pfaengine_app` are defence in depth: the app role is stopped
  by `permission denied` before the trigger is even reached, while a
  superuser session is stopped by the trigger exception.
- **WORM tables** (0013 triggers): `ledger_entry`, `ledger_posting`,
  `audit_event`, `kyc_record`, `statement_record`. The earlier
  `REVOKE ... FROM PUBLIC` statements in 0001/0002 remain in place for the
  non-owner roles but are no longer the enforcement mechanism.
- **CDC** keeps working unchanged: the Debezium connector currently
  authenticates as `postgres` (superuser implies REPLICATION). The cleaner
  option is to point `database.user`/`database.password` in
  `deploy/debezium/postgres-source.json.tpl` at `pfaengine_replication`
  (created by 0013 with the REPLICATION attribute and SELECT on exactly the
  published tables). Switching the connector template is tracked with the
  CDC workstream; either role satisfies pgoutput.

## First-time setup

1. Apply migrations (superuser DSN — this is the only service that may run
   DDL):

   ```sh
   docker compose up migrate          # or: DATABASE_URL=postgres://postgres:***@host:5432/pfaengine \
                                    #     go run ./cmd/migrate
   ```

   Migration 0013 creates both roles **without passwords** (fail-closed: a
   role with no password cannot log in), installs the five WORM triggers,
   and grants least-privilege access.

2. Set role passwords (once, as superuser). Use the value from
   `POSTGRES_APP_PASSWORD` in `.env` (`.env.example` ships the dev default
   `pfaengine-app`, which matches the compose DSN default):

   ```sql
   ALTER ROLE pfaengine_app         PASSWORD 'pfaengine-app';  -- dev only; strong secret in prod
   ALTER ROLE pfaengine_replication PASSWORD '<strong-secret>';
   -- Analytics roles (0016) — dev defaults match the compose DSN defaults:
   ALTER ROLE pfaengine_read       PASSWORD 'pfaengine-read';
   ALTER ROLE pfaengine_analytics  PASSWORD 'pfaengine-analytics';
   ```

   ```sh
   PGPASSWORD="$POSTGRES_PASSWORD" psql "$DATABASE_URL" -c \
     "ALTER ROLE pfaengine_app PASSWORD '$POSTGRES_APP_PASSWORD'"
   ```

3. Bring up the stack. The Go services connect as `pfaengine_app` via
   `POSTGRES_APP_PASSWORD`; `migrate` and the Debezium connector keep the
   superuser/`POSTGRES_PASSWORD` credential. `analytics-run` no longer
   uses the superuser: its extract runs as `pfaengine_read`
   (`ANALYTICS_READ_DATABASE_URL`) and its gold export as
   `pfaengine_analytics` (`ANALYTICS_DATABASE_URL`) — see migration 0016
   and docs/ANALYTICS.md. analytics-svc and the Grafana datasource read
   the analytics schema as `pfaengine_read`.

   If the cluster previously exported gold tables as the `postgres`
   superuser, those tables are owned by `postgres` and
   `pfaengine_analytics` cannot drop them. One-time fix (gold tables are
   derived artifacts — the next export rebuilds them):

   ```sql
   DROP SCHEMA analytics CASCADE;   -- next analytics-run export recreates it
   ```

## Rotation procedure

Password rotation is online and does not require a schema change:

1. `ALTER ROLE pfaengine_app PASSWORD '<new>';` as superuser.
2. Update `POSTGRES_APP_PASSWORD` in the secret manager / `.env`.
3. Rolling-restart the app services (compose: `docker compose up -d`).
   Old connections drain naturally; Postgres never caches passwords.
4. Same flow for `pfaengine_replication`; re-register the Debezium
   connector (`deploy/debezium/register.sh`) if its credential changed.

Rotate on the compliance schedule and immediately on any suspected leak.
Audit-role usage: `SELECT usename, application_name, client_addr FROM
pg_stat_activity;` — no request-serving service should appear as
`postgres`.

## WORM corrections (append-only model)

There is no UPDATE or DELETE path on the five WORM tables — for anyone.
Corrections are new rows:

- **Ledger**: post a reversal entry — a new `ledger_entry` with
  `reversal_of` set to the original entry id, with `ledger_posting` rows
  whose debit/credit sides mirror and negate the original. The account
  balance is always the sum over the append-only postings, so the audit
  trail shows the mistake *and* its correction (FR-302).
- **KYC evidence**: a corrected verification is a new `kyc_record` row;
  evaluators read the latest row per member/kind.
- **Statements**: regeneration inserts a new `statement_record` for the
  period (new verify-code hash); superseded rows remain as evidence.
- **Audit events**: never corrected — the hash chain
  (`H(n) = sha256(H(n-1) | record)`, `internal/audit`) makes any edit
  detectable, and the trigger makes it impossible.

Schema-level changes on WORM tables (adding a column, etc.) are DDL and
still work — the trigger blocks row UPDATE/DELETE only. If a future
migration must *rewrite* WORM rows (should never happen in production),
a superuser may `DROP TRIGGER ..._worm`, perform the change, and re-apply
0013; doing so is a reportable compliance event.

## Verifying WORM enforcement

Run against any environment (works as `postgres` — that is the point; the
trigger binds the owner too):

```python
import psycopg2
conn = psycopg2.connect("postgres://postgres:***@host:5432/pfaengine?sslmode=disable")
conn.autocommit = True
cur = conn.cursor()
cur.execute("INSERT INTO ledger_entry(id, tenant_id, memo) VALUES('worm-selftest','ops','selftest')")
try:
    cur.execute("UPDATE ledger_entry SET memo='tampered' WHERE id='worm-selftest'")
    print("FAIL: UPDATE succeeded")
except psycopg2.Error as e:
    print("OK:", e.diag.message_primary)   # ledger_entry is append-only (WORM)
```

Expected: `OK: ledger_entry is append-only (WORM)`. psql equivalent:

```sql
INSERT INTO ledger_entry(id, tenant_id, memo) VALUES('worm-selftest','ops','selftest');
UPDATE ledger_entry SET memo='tampered' WHERE id='worm-selftest';
-- ERROR:  ledger_entry is append-only (WORM)
DELETE FROM ledger_entry WHERE id='worm-selftest';
-- ERROR:  ledger_entry is append-only (WORM)
```

Also verify the app role cannot escalate:

```sql
SET ROLE pfaengine_app;
UPDATE ledger_entry SET memo = 'x';   -- ERROR: permission denied for table ledger_entry
CREATE TABLE t(id int);               -- ERROR: permission denied for schema public
RESET ROLE;
```

## Backup / restore / PITR

Nightly `pg_dump -Fc` backups + quarterly restore drills are live since the
Wave-3 DR workstream — **the full procedure, RPO/RTO targets, and fidelity
matrix are in [DR.md](DR.md)**. Tooling: `scripts/backup.sh` (cron via
`deploy/backup.Dockerfile` / `deploy/k8s/backup-cronjob.yaml`) and
`scripts/restore-verify.sh` (restore + per-table row-count verification
against the backup-time manifest). `pgdata` volume snapshots remain
crash-consistent fallbacks only.

### Restore summary (details in DR.md §Restore drill)

1. Provision a scratch cluster/database — never restore over production.
2. `scripts/restore-verify.sh <archive> <target-DSN>` — verifies the sha256
   sidecar, restores (`pg_restore` for `.dump`, replay for `.sql.gz`), and
   compares per-table row counts to the manifest; exit non-zero on mismatch.
3. COPY-mode fallback archives carry PKs/data only: re-apply
   `db/migrations/*.sql` afterwards to restore triggers, indexes and
   functions. WORM triggers are replayed during WAL redo like any other
   DDL/DML, so a PITR-restored cluster retains enforcement; a base backup
   taken before 0013 must have migrations re-applied.

Point-in-time recovery (WAL archiving + `restore_command`) setup notes are
in DR.md §"Optional: WAL archiving" (RPO ~5 min target).

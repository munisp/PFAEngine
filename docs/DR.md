# PFAEngine — Disaster Recovery (backup, restore, RPO/RTO)

PenCom-regulated pension platform: member money movement and the WORM audit
trail make data loss a reportable incident. This document is the DR plan and
the quarterly restore-drill procedure. Operational DB detail (roles, WORM,
rotation) stays in [RUNBOOK-DB.md](RUNBOOK-DB.md); this file owns the
backup/restore side.

## RPO / RTO targets

| Tier | Mechanism | RPO | RTO |
|---|---|---|---|
| Baseline (this wave) | Nightly `pg_dump -Fc` via `scripts/backup.sh` (CronJob 02:17 UTC) + off-box copy to object storage | **24 h** | **4 h** |
| Target (recommended) | + continuous WAL archiving (CloudNativePG `barmanObjectStore`, or `archive_command` to MinIO/S3) enabling PITR | **~5 min** | **4 h** |

RTO 4 h budget (baseline): provision cluster (30–60 min) → locate + checksum
archive (15 min) → `pg_restore` (30–90 min at current size) → re-apply
migrations if needed / verify (30 min) → re-register Debezium, re-run lake
extract, cut over DNS/Ingress (30 min).

### Optional: WAL archiving (RPO ~5 min)

With CloudNativePG (the recommended k8s data tier — see
`deploy/k8s/kustomization.yaml`), WAL archiving is a cluster stanza:

```yaml
spec:
  backup:
    barmanObjectStore:
      destinationPath: s3://pfaengine-dr/wal
      s3Credentials: { ... }
      wal: { compression: gzip }
  # plus spec.backup.retentionPolicy: "30d"
```

Compose equivalent: run postgres with
`-c archive_mode=on -c archive_command='mc cp %p local/pfaengine-wal/%f'`
(alongside the existing `wal_level=logical`). Point-in-time recovery then
restores the latest base backup and replays WAL to the target time
(`restore_command` / CloudNativePG `recovery.targetTime`). WORM triggers
survive WAL replay — see RUNBOOK-DB.md.

## What is backed up

| Asset | Backup path | Notes |
|---|---|---|
| Postgres (system of record) | `scripts/backup.sh` → `/backups` PVC + storage-svc (OpenDAL → MinIO/S3) | The ONLY non-derivable store: ledger, members, contributions, WORM audit, `state_snapshot` engine durability (incl. retiree register/payroll, benefit claims, all snapshot engines — restored by boot rehydration), Tranche-17 innovation rows (fraud cases, API keys, webhooks, agents, nominations, mortgage applications, escalation rules — rehydrated into the in-memory engines on boot, see "Persistence & rehydration" below) |
| Object blobs (KYC docs, statements) | MinIO bucket versioning + lifecycle (below) | storage-svc is a stateless gateway; persistence is the bucket |
| Analytics lakehouse (parquet bronze/silver/gold) | **Not backed up — rebuildable** from Postgres (see below) | Delete and re-run the extract |
| Kafka topics | Rebuildable via Debezium re-snapshot | Source of truth is Postgres |
| Secrets | Vault (external to cluster) + ESO re-materialises `pfaengine-secrets` | See Secrets recovery |
| OpenSearch / FalkorDB / ML registry | Rebuildable (reindex / re-extract / re-promote) | Replicas of Postgres state |

## Backup fidelity matrix

`scripts/backup.sh` runs in two modes (auto-detected, `BACKUP_MODE` to force):

| | `pg_dump` mode (preferred) | `copy` mode (fallback) |
|---|---|---|
| When | pg_dump present (production image `deploy/backup.Dockerfile`) | minimal hosts whose pg tarball ships only initdb/pg_ctl/postgres |
| Format | custom `.dump` (compressed, selective restore) | plain-SQL `.sql.gz` |
| Tables + data | full | full (COPY blocks; row counts verified by restore-verify) |
| Constraints / indexes / triggers | full (incl. WORM triggers 0013) | **PKs only** — re-apply `db/migrations/*.sql` after restore |
| Sequences | full | recreated + `setval` |
| Functions / views / extensions / roles | full | **not captured** — re-apply migrations |

The fallback exists so a DR drill is never blocked by a thin rescue host.
**Production backups must come from the pg_dump image.** Every archive
carries a `*.manifest.json` (per-table row counts captured at backup time)
and a `*.sha256` sidecar; both are uploaded alongside the archive.

## Running backups

Compose (service defined per the snippet in this wave's report /
`deploy/backup.Dockerfile` header):

```bash
docker compose up -d backup          # crond runs BACKUP_CRON (default 17 2 * * *)
docker compose exec backup backup.sh # ad-hoc run
```

Kubernetes: `deploy/k8s/backup-cronjob.yaml` (native CronJob, PVC
`backupdata`). Env: `DATABASE_URL` (superuser, or a least-privilege role with
`pg_read_all_data`), `RETENTION_DAYS` (default 14), and optionally
`STORAGE_SVC_URL` + `STORAGE_SVC_TOKEN` for the off-box copy via the OpenDAL
gateway (`PUT /obj/backups/<file>`; presign is GET-only by design, so uploads
use the authed PUT path — see `storage-svc/src/presign.rs`).

## Restore drill procedure (quarterly, mandatory)

A backup that has never been restored is a rumour. Each quarter:

1. **Provision a scratch cluster** (never restore over production):
   ```bash
   initdb -D /tmp/pgrestore -U postgres
   pg_ctl -D /tmp/pgrestore -o "-p 55433" start
   createdb -h localhost -p 55433 -U postgres dr_verify
   ```
   (k8s equivalent: `kubectl run` a postgres:16-alpine pod, or a CloudNativePG
   recovery cluster from the object store.)
2. **Fetch the latest archive** from object storage
   (`GET /obj/backups/<file>?exp=..&sig=..` presigned via storage-svc) or use
   the local `/backups` copy. Verify the `.sha256` sidecar
   (`restore-verify.sh` does this automatically and refuses corrupt archives).
3. **Restore + verify**:
   ```bash
   scripts/restore-verify.sh /backups/pfaengine-<ts>.dump \
     postgres://postgres@localhost:55433/dr_verify?sslmode=disable
   ```
   Prints PASS/FAIL per table against the backup-time manifest and exits
   non-zero on any mismatch (also usable in CI). COPY-mode archives are
   intentionally NOT idempotent (they fail loudly on duplicate keys rather
   than double-loading a target) — always replay into a fresh database.
4. **If the restored cluster will serve traffic** and the archive was
   COPY-mode: re-apply `db/migrations/*.sql` to restore triggers (incl.
   WORM), non-PK indexes, FKs and functions. pg_dump archives need nothing.
5. **Record** the drill (date, archive, mode, duration, result) in the ops
   log; any FAIL is a sev-2 incident against the backup pipeline.

## Object storage (DR copies + blobs)

Enable bucket versioning so a ransomware/bug overwrite cannot destroy the
only copy (MinIO example):

```bash
mc alias set local http://localhost:9000 "$S3_ACCESS_KEY" "$S3_SECRET_KEY"
mc version enable local/pfaengine          # backups bucket
mc version enable local/kyc-documents      # member PII blobs
# Lifecycle: expire non-current versions after 30d, keep backups 90d:
mc ilm rule add --expire-days 90 --noncurrent-expire-days 30 local/pfaengine
```

On real S3, use a `LifecycleConfiguration` (Glacier transition after 30 d,
expiration after 90 d) and a bucket in a SEPARATE account/region from the
primary — an AZ loss must not take the backups with it.

## Lake rebuild story

The lakehouse (`analytics/`, parquet bronze/silver/gold) is **derived**:
Postgres is the source of truth. After a DR event do not restore the lake —
rebuild it:

```bash
docker compose run analytics-run    # full Postgres -> bronze -> silver/gold
                                    # extract, then gold export back into the
                                    # analytics schema (analytics-svc turns 200)
```

CDC mode: re-register the connector first (below); the bronze zone resumes
from the re-snapshot, and `cdc_watermark.json` is recreated by the consumer.

## Kafka / Debezium recovery

Kafka topics are derived state. On a fresh cluster:

1. Create the database publication's slot consumer:
   `deploy/debezium/register.sh` (idempotent `PUT .../config`) re-registers
   `pfaengine-postgres-source` — with `snapshot.mode` initial it re-snapshots
   all tables in the `pfaengine_pub` publication (migration 0011) and
   resumes streaming. Env: `CONNECT_URL`, `DB_PASSWORD`/`POSTGRES_PASSWORD`.
2. Recreate application topics by letting producers republish (events are
   re-derivable from Postgres where ordering matters — ledger is append-only).
3. Note: a restored Postgres has NEW replication slots; old offsets in Kafka
   are meaningless across a PITR — always re-snapshot rather than reusing
   offsets (this is what `register.sh` does).

## Secrets recovery

- Vault is the secret system of record and lives OUTSIDE the blast radius
  (separate cluster/account, its own backup). Recovery order: Vault first,
  then everything else can re-derive.
- On a rebuilt cluster: install ESO → apply
  `deploy/k8s/external-secrets.yaml` → it re-materialises
  `pfaengine-secrets` from Vault; pods then start with no manual secret
  handling. Inventory mirrors `.env.example`.
- If Vault itself is lost: re-issue from the offline break-glass procedure
  (docs/SECURITY.md) — DB passwords via `ALTER ROLE`, vendor keys from the
  vendor consoles. Rotation procedure is in RUNBOOK-DB.md.
- **`SNAPSHOT_ENC_KEY` is DR-critical.** When it is set, every
  `state_snapshot` payload is AES-256-GCM sealed (member PII at rest;
  see "Persistence & rehydration" below). A restored database WITHOUT the
  key cannot read those rows (`persist.ErrKeyRequired` — engines boot
  empty, e.g. retiree suspension state and benefit claims would be lost).
  The key is 32 bytes (hex/base64) held in Vault like every other secret;
  losing it while it is set is equivalent to losing the snapshot table.
  Rotate with a dual-read window: deploy the new key to a NEW repo
  instance only after all rows are re-sealed (delete-and-rewrite via the
  engines' write-through is the supported path — reads auto-detect the
  envelope, so plaintext rows from before key introduction keep working).

## Persistence & rehydration (engine durability)

In-memory engines persist through two complementary paths, both restored
on boot and both covered by the Postgres backup above:

1. **Generic snapshots** (`state_snapshot`, migration 0009 +
   `internal/persist`): ~20 engines write through JSON documents keyed by
   (kind, tenant, entity) and rehydrate via `Restore` at boot. Coverage
   includes the retiree register (`retiree.retiree` — liveness/suspension
   state that gates pension payroll, plus `retiree.payroll_run`) and
   benefit claims (`benefit.claim` — full claim lifecycle SUBMITTED →
   DOCS_VERIFIED → APPROVED → PAYMENT_INSTRUCTED → PAID, including the
   ledger references `PAYOUT:{claimID}` / `SETTLE:{claimID}` which stay
   resolvable because the ledger journal is itself durable).
   **At-rest PII encryption:** when `SNAPSHOT_ENC_KEY` is set (32 bytes,
   hex or base64 — `internal/persist.CipherFromEnv`), the SnapshotRepo
   seals every payload with AES-256-GCM (random nonce prepended to the
   ciphertext; AAD = `tenant_id|entity_id` binds rows to their
   coordinates) and opens it on read. Legacy plaintext rows pass through
   and are sealed on their next write; with the variable unset the repo
   stays plaintext (dev/test only).
2. **Dedicated rows + boot rehydrate** (migration 0007 +
   `store.InnovateRepo`): fraud cases, embedded API keys + webhook
   subscriptions, agent network + WORM commission ledger, succession
   nominations (WORM versions), mortgage equity applications and
   escalation rules write through to their tables and are loaded back
   into the in-memory engines at boot (`LoadCase`/`LoadKey`/`LoadWebhook`/
   `LoadAgent`/`LoadEnrolment`/`LoadCommission`/`Load`/`LoadRule`),
   idempotently with ID sequences advanced past restored IDs.
   The WORM tables (`agent_commission`, `nomination`) are append-only —
   restore drills are INSERT-only and unaffected by the WORM triggers.
3. **Member registry** (migration 0001 canonical tables +
   `store.MemberRepo`): the `internal/member` registry writes through
   every mutation to `person`, `rsa_account` and `nominee` — person
   records with their SCM-03 lifecycle category, RSAs with PenCom PIN /
   PIN status / contribution rate, and nominees with their FR-201
   evidence references. On boot `member.Registry.Restore` rehydrates
   each configured tenant (`LoadPersons`/`LoadRSAs`/`LoadNominees`),
   rebuilds the by-PIN index from ISSUED RSAs (so restored PINs keep
   rejecting duplicates with `ErrDuplicatePIN`) and advances the ID
   sequence past every restored `prs-`/`rsa-`/`nom-` suffix. **DB wins:**
   restore reconciles both directions — volatile memory-only entries
   (e.g. after a swallowed write-through failure, reported via
   `persist.OnError`) are dropped, durable rows overwrite same-ID memory
   entries, and no events are republished during rehydration.
   Wave 7 closed the last two member-registry gaps: migration 0019 added
   `rsa_account.pin_fail_reason` (the PenCom rejection reason is durable
   alongside the FAILED status) and migration 0020 added `rsa_employment`
   — employment history (open-ended current row plus end-dated prior
   employments) rehydrates with the RSA on boot, and the ID sequence
   advances past restored `emp-` suffixes.

## Runbook index

| Runbook | Covers |
|---|---|
| **DR.md** (this file) | RPO/RTO, backup/restore, drill, lake/Kafka/secrets recovery |
| [RUNBOOK-DB.md](RUNBOOK-DB.md) | Role model, first-time setup, rotation, WORM verification, restore section |
| [SECURITY.md](SECURITY.md) | Secret handling, rotation policy, break-glass |
| [CILIUM-EBPF.md](CILIUM-EBPF.md) | Network policy rollout/enforcement |
| [CDC.md](CDC.md) | Debezium connector ops (pre-DR-rebuild reference) |
| [OPENDAL.md](OPENDAL.md) | storage-svc gateway contract (backup upload path) |
| [ANALYTICS.md](ANALYTICS.md) | Lakehouse layout for the rebuild procedure |

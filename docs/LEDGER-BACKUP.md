# PFAEngine — Ledger Backup & Restore (Postgres journal + TigerBeetle)

Wave 16 adopts TigerBeetle as the ledger hot path while the Postgres
journal (0013 WORM `ledger_entry`/`ledger_posting`) remains the
shadow/backup — see [TIGERBEETLE.md](TIGERBEETLE.md) for the architecture
and the AC-05 adoption gate (`internal/tbgate`,
[TRACEABILITY.md](TRACEABILITY.md)). This document is the operator runbook
for **backing up and restoring both stores**. The platform-wide DR plan
(RPO/RTO rationale, WAL/PITR target, object-storage wiring) stays in
[DR.md](DR.md); operational DB detail (roles, WORM triggers, rotation)
stays in [RUNBOOK-DB.md](RUNBOOK-DB.md).

## What protects what

| Store | Primary protection | Cold/off-box copy | Restore unit |
|---|---|---|---|
| Postgres (system of record incl. the ledger journal) | Nightly `scripts/backup.sh` (`pg_dump -Fc`, covers **all** user tables — `ledger_entry`, `ledger_posting`, `ledger_account` included — verified by `scripts/restore-verify.sh`) | storage-svc (OpenDAL → MinIO/S3) upload by `backup.sh` | Whole-database archive |
| Postgres **ledger journal** (canonical replay payload) | `scripts/backup-tb.sh journal-export` → gzipped **JSONL**, one JSON object per journal entry with postings, durable replay order `(tenant_id, seq)` (migration 0017) | same storage-svc upload convention (`obj/backups/<file>`) | JSONL journal, replayable into **either** store |
| TigerBeetle cluster | **3-node replication is the primary backup** — any single replica loss is re-replicated from the quorum; take replicas down/copies one at a time so the quorum never drops below two | `scripts/backup-tb.sh tb-snapshot` (per-replica data-file copy + sha256 + manifest + upload) | One replica's `.tigerbeetle` data file |

### Why the journal dump is the canonical replay source

A TigerBeetle data-file snapshot restores a **replica** to *some* point in
time; it is not portable (a data file belongs to its replica index and
cluster id) and it is not auditable. The Postgres journal dump is the
opposite: deterministic, ordered, content-addressable (sha256 sidecar),
and store-agnostic. It is the payload that can:

1. **rebuild Postgres** — restore the journal tables from the archive,
   then boot-rehydration replays the engines (`ledger.Restore` over
   `LedgerRepo.LoadAll`), and
2. **rebuild TigerBeetle** — re-post every journal entry to a **fresh
   cluster** in `seq` order (`internal/tbledger.Engine` posts one linked
   transfer chain per entry), after which the **parity job must report
   `status=match`** — the same replay the AC-05
   `ledger-replay-parity` capability gates on.

That is also why the parity job exists continuously (cron
`SCHED_TB_PARITY`, daily 08:13, `POST /api/v1/jobs/tb-parity`): parity is
not a one-time adoption hurdle, it is the running proof that the shadow
journal and the hot path carry the same money.

## RPO / RTO

| Tier | Mechanism | RPO | RTO |
|---|---|---|---|
| Baseline | Nightly `backup.sh` + `backup-tb.sh journal-export` (off-box via storage-svc) | **24 h** | **4 h** (Postgres) |
| TigerBeetle replicas | 3-node quorum; per-replica snapshots between nightly exports | **0** for single-replica loss (quorum re-replicates); **≤ 24 h** for full-cluster loss (rebuild from journal export) | minutes (replica rejoin); **4 h** (cluster rebuild from journal, dominated by re-post throughput) |
| Target (recommended) | + continuous WAL archiving (PITR, see [DR.md](DR.md)) and journal-export every 6 h | **~5 min** (Postgres); ≤ 6 h journal replay window for TB rebuilds | **4 h** |

`RETENTION_DAYS` (default 14) prunes local artifacts in `BACKUP_DIR` for
both scripts; object-storage lifecycle is the bucket's policy (see
[DR.md](DR.md)).

## Running the backups

```sh
# Postgres full archive (existing flow — ledger tables included):
DATABASE_URL=postgres://... STORAGE_SVC_URL=... STORAGE_SVC_TOKEN=... \
  scripts/backup.sh

# Canonical journal export (JSONL replay payload) + optional TB snapshots:
DATABASE_URL=postgres://... \
TB_DATA_FILES="/var/lib/tb0/0_0.tigerbeetle /var/lib/tb1/0_1.tigerbeetle /var/lib/tb2/0_2.tigerbeetle" \
TB_LIVE_COPY_ACK=yes \
STORAGE_SVC_URL=... STORAGE_SVC_TOKEN=... \
  scripts/backup-tb.sh all
```

**TigerBeetle data-file snapshot guidance** (`backup-tb.sh tb-snapshot`):
the script refuses to copy unless `TB_LIVE_COPY_ACK=yes`. The safe
procedure is to **quiesce the replica first** — stop the `tigerbeetle`
process (the quorum stays live on the remaining two replicas), copy the
data file, restart and let the replica re-sync — or take a
filesystem/volume snapshot and copy from that. A live copy
(`TB_LIVE_COPY_ACK=yes`) is *crash-consistent*: TigerBeetle recovers from
a torn data file on start, so the copy is usable, but it is not
point-in-time. Rotate replicas across runs so no replica is repeatedly
disturbed.

## Restore drill (quarterly, and before any AC-05 evidence submission)

1. **Locate + verify artifacts.** Pull the nightly archive set from
   object storage; `sha256sum -c` every sidecar (both scripts emit
   `sha256sum -c`-compatible sidecars and self-verify at backup time).
2. **Restore Postgres.** `pg_restore` the `.dump` into a scratch cluster
   (or replay the `copy`-mode `.sql.gz` and re-apply `db/migrations`), then
   run `scripts/restore-verify.sh` — row counts must match the manifest.
3. **Replay the journal into a fresh TigerBeetle cluster.**
   `tigerbeetle format` a new data file per replica, start the cluster,
   and re-post the JSONL journal in `seq` order through
   `internal/tbledger.Engine` (one linked transfer chain per journal
   entry). The replay is deterministic — the journal is the source of
   truth, so any divergence here is a restore defect, not a data question.
4. **Prove parity.** Point member-svc at the restored Postgres and the
   rebuilt cluster and run `POST /api/v1/jobs/tb-parity` (staff). The
   summary must report `mode=tigerbeetle, status=match` with
   `divergences=[]`; a `diverged` run escalates a P1 case and fails the
   drill. Capture the job-run summary JSON — it is drill evidence.
5. **Single-replica TB restore (spot-check).** Stop one replica, restore
   its data file from the latest `tb-replicaN-*.tigerbeetle` snapshot,
   restart, and confirm it re-syncs to the quorum
   (`tigerbeetle inspect` / cluster logs). This validates the
   replication-first backup story.
6. **Record the drill.** Date, operator, artifact checksums, durations
   (vs the RTO budget), and the parity summary go into the drill log; feed
   the AC-05 evidence file (next section).

## AC-05 gate evidence workflow

Adoption of TigerBeetle as the hot path requires all six capabilities in
`tbgate.RequiredCapabilities()` to pass **with evidence**
(`tbgate.Assess`). The template is
[`deploy/tb-gate-evidence.example.json`](../deploy/tb-gate-evidence.example.json)
(one `{name, passed, evidence}` object per capability). This drill
produces the evidence for two of them:

- **`backup-restore-drill`** — the drill log from the steps above
  (artifact checksums, `restore-verify.sh` output, replica rejoin proof,
  durations).
- **`ledger-replay-parity`** — the `tb-parity` job summaries from the
  drill (step 4) plus continuous production runs: every run writes a
  WORM audit-chain record (`job.tb-parity`) and a scheduler `job_run`
  row, so parity evidence is tamper-evident and continuous rather than a
  one-off attachment.

Fill in the template, keep it under change control with the deployment,
and assess before flipping the dual-write switch (`internal/ledgerswitch`)
to TigerBeetle-primary. A divergence at any time — drill or production —
opens a P1 compliance case (dedup-merged while open), so regressions
cannot go unnoticed.

## Artifacts reference

| Artifact | Producer | Contents |
|---|---|---|
| `pfaengine-<ts>.dump` (+`.manifest.json`, `.sha256`) | `scripts/backup.sh` | Full Postgres custom-format archive |
| `pfaengine-journal-<ts>.jsonl.gz` (+`.manifest.json`, `.sha256`) | `scripts/backup-tb.sh journal-export` | Canonical ledger journal replay payload (JSONL: `{seq,id,tenant_id,memo,reference,reversal_of,posted_at,postings[{account_id,debit_kobo,credit_kobo}]}` per line) |
| `tb-replica<N>-<ts>.tigerbeetle` (+`.manifest.json`, `.sha256`) | `scripts/backup-tb.sh tb-snapshot` | One TigerBeetle replica's data file |

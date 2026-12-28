# Fund-Flow Atomicity (Wave 32)

Wave 32 audited every path that moves money — contribution posting,
benefit payouts, inter-PFA RTS transfers, death-benefit payouts, FCY
returns, Mojaloop settlements — across every middleware the value or its
events touch: Postgres, TigerBeetle, Kafka, Dapr pub/sub, Temporal,
Redis. This document is the audit result and the hardening shipped.

## The guarantee stack (post-Wave 32)

| # | Boundary | Mechanism | Failure semantics |
|---|----------|-----------|-------------------|
| 1 | Journal write → Postgres | `store.LedgerRepo.SaveEntry`: entry + postings + outbox event in ONE transaction | tx rollback = nothing happened; `LEDGER_PERSIST_MODE=fail_closed` makes Post fail rather than accept memory-only money |
| 2 | Journal write (transient PG outage) | in-engine retry queue (`StartPersistRetry`, 2s flush) + `PersistQueueDepth`/`PersistFailures` health signals | entry retries until durable; ambiguous commit-then-error collapses via content-idempotent SaveEntry |
| 3 | Journal commit → Kafka/Dapr event | **transactional outbox** (`ledger_outbox`, migration 0044) + `stream.OutboxRelay` | event is durably queued with the money; relay drains at-least-once; consumers dedupe on `(topic, aggregate_id=entry_id)` |
| 4 | Posting → TigerBeetle (dual mode) | deterministic transfer IDs + linked atomic chains + `MaxBatchTransfers` guard | replayed posts answer `TransferExists`, never double-apply; primary failure = fail-closed, shadow untouched |
| 5 | TB primary → PG shadow | idempotent mirror (dedupe by reference, O(1) `HasReference`) | shadow lag counted, parity cron (08:13) diffs TB history vs shadow |
| 6 | Multi-step money flows | Temporal workflows with idempotent activities (read-back on 4xx) + saga compensation | `TransferWorkflow` settlement failure → `CompensateTransferSettlement`; `ClaimWorkflow`/`DeathClaimWorkflow` payout failure → `CompensateClaimApproval` ops alert |
| 7 | Client retries / re-uploads | deterministic ledger references; callers re-check `HasReference` before posting | double submission collapses to one journal entry |
| 8 | Corrections | reversal entries only (WORM triggers block UPDATE/DELETE) | immutable audit trail (FR-306/NFR-05) |

## What the audit found (and what changed)

**G1 — event loss after commit (closed).** The engine published
`ledger.entry.posted` to Kafka/Dapr *after* the Postgres commit,
fire-and-forget (`stream.BusAdapter` logged and swallowed failures). A
broker outage or crash in that window silently lost a money event.
**Fix:** migration 0044 + outbox insert inside `SaveEntry`'s transaction
+ `OutboxRelay` (member-svc, one per cluster — all four ledger-writing
services share the same journal database).

**G2 — memory-only money on PG outage (closed).** The write-through was
fail-open (NFR-10): a Postgres failure left the entry only in RAM, where
a restart would silently lose it. **Fix:** background retry queue drains
until durable; `LEDGER_PERSIST_MODE=fail_closed` (recommended for
production in postgres mode) makes the write itself atomic-or-absent —
the caller's idempotent retry-by-reference drives recovery. In dual mode
the PG shadow intentionally stays fail-open (lag is its design contract;
the parity job is the net), so the mode applies only when the engine is
the primary.

**G3 — saga gaps (closed).** `TransferWorkflow` returned a bare error if
settlement failed after RTS confirmed receipt — an ambiguous
value-moved-or-not state with no compensating action.
`DeathClaimWorkflow` did the same on payout failure. **Fix:** both now
compensate (ops alert + reconciliation flag) before surfacing the error;
the new `CompensateTransferSettlement` activity is registered and
test-covered.

## Honest caveats (unchanged by this wave)

- **At-least-once means duplicates.** Consumers that are not idempotent
  on `(topic, aggregate_id)` will double-act. All in-repo bridge handlers
  are idempotent; third-party consumers must implement the same dedupe.
- **Crash + full retry queue** (10k entries, i.e. a catastrophic PG
  outage) still falls back to the pre-existing fail-open restart
  semantics. The queue-full condition screams through `OnError`
  (CRITICAL) — alert on it.
- **Fail-closed persist is opt-in** (`LEDGER_PERSIST_MODE=fail_closed`)
  to preserve the NFR-10 availability default. Enable it for production
  postgres-mode deployments.
- **Per-service in-memory projections** converge via Postgres
  (read-through `Restore` before balance reads); a service never sees
  another service's postings *between* refreshes. Balance-critical reads
  already refresh; treat any new cross-service read path accordingly.
- **Temporal activity stubs**: activities with an unset `*_BASE_URL`
  log-and-succeed for hermetic tests. Production wiring sets real URLs —
  verified in the live Temporal runs — but a misconfigured deployment
  would no-op a money step loudly (actlog "stub"), not silently.
- **AC-05 remains 5/6**: TigerBeetle-as-primary stays gated on the 72h
  soak (`TB_SOAK_MINUTES=4320`). Until then `dual`/`tigerbeetle` boot is
  fail-closed and Postgres remains the production write truth.

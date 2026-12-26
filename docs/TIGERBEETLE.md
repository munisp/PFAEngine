# TigerBeetle Ledger (Wave 16)

PFAEngine is adopting [TigerBeetle](https://tigerbeetle.com) as the ledger
**hot path**, keeping the Postgres journal (0013 WORM
`ledger_entry`/`ledger_posting`) as the **shadow/backup**. Adoption is gated
by **AC-05** (`internal/tbgate`, see [TRACEABILITY.md](TRACEABILITY.md)):
Postgres remains the default ledger until all six operational capabilities —
including `ledger-replay-parity` — pass with evidence.

```
                 Wave 16 Track A (this doc)            Wave 16 Track B
 ┌──────────────────────────────────────────┐   ┌───────────────────────────┐
 │ internal/tbledger                        │   │ internal/ledgerswitch     │
 │  Client (seam over tigerbeetle-go)       │──▶│  dual-write switch        │
 │  Engine (OpenAccount/Post/Balance/       │   │ internal/ledgerparity     │
 │          Entries/Journal/TBJournal)      │──▶│  AC-05 replay-parity job  │
 │ internal/store.TBAccountMapRepo (0036)   │   └───────────────────────────┘
 └──────────────────────────────────────────┘
```

## Architecture

- **Hot path**: `internal/tbledger.Engine` posts double-entry journal entries
  to the cluster as **one linked transfer chain per entry** — one TB transfer
  per posting pair, `flags.linked` on every event but the last, so the entry
  commits atomically or not at all.
- **Shadow/backup**: the dual-write switch (Track B) keeps the Postgres
  journal byte-for-byte in step; the parity job replays both and compares
  (`tbgate.LedgerParity`).
- **Money-path coverage (closed in Wave 19)**: the Wave-16 dual-mode
  bypass — recon (`recon.AttachLedger`) and ISPO (`ispo.SetLedger`)
  postings landing shadow-only because they held the concrete
  `*ledger.Ledger` — is closed: both engines now take the switchable
  `ledgerswitch.Backend` and cmd/member-svc wires them with
  `d.moneyLedger()`, so their postings route to the TigerBeetle primary
  (mirrored into the shadow) in `dual`/`tigerbeetle` mode and stay
  Postgres-only (zero behavior change) in `postgres` mode.
- **Amounts** stay integer minor units end to end (kobo/cents, DA-03) —
  TigerBeetle has no floats.

### Account mapping (`internal/tbledger/mapping.go`)

- **TB account id (u128)**: first 16 bytes of
  `sha256("pfaengine/tb-account/v1|" + tenant + "|" + account_id)`.
  Deterministic, collision-safe at our scale (~10^-27 birthday bound at 10^6
  accounts/tenant), with `tb_account_map (tenant_id, tb_id)` UNIQUE as the
  collision alarm. Forbidden values (0, 2^128-1) rehash with a deterministic
  retry suffix. The registry (migration `0036`) is the **reverse lookup**
  (tb_id → account_id) for the parity job and ops tooling.
- **TB ledger = currency**: `1=NGN`, `2=USD`. Note the deliberate inversion
  of the early brief sketch (which had ledger=account-type): TigerBeetle
  requires both legs of a transfer and the transfer itself to share one
  ledger, and double-entry postings almost always cross account types
  (Asset cash → Liability RSA). Currency is the only dimension postings
  never cross, so currency is the TB ledger. Cross-currency pairs are
  rejected engine-side with an FX-bridge error.
- **TB account code = type**: `1=ASSET, 2=LIABILITY, 3=EQUITY, 4=INCOME,
  5=EXPENSE, 6=SUSPENSE`. TB transfer code `1` = ordinary journal posting.

### Idempotency scheme

- `OpenAccount` is idempotent: the deterministic id makes re-opens answer
  `AccountExists`, which the engine treats as success (unlike the in-memory
  engine's `ErrAccountExist`).
- `Post` derives each transfer id as the first 16 bytes of
  `sha256("pfaengine/tb-transfer/v1|" + tenant + "|" + ref + "|" + debit +
  "|" + credit + "|" + seq)` (`seq` = posting-pair index). Re-posting the
  same reference reproduces identical ids; TigerBeetle answers
  `TransferExists` for every event and the engine returns
  `ErrDuplicateRef` with **zero double-apply**. Same reference with
  *different* postings is a hard error (id conflict), never silent.
- The entry reference is also stamped into `user_data_128`
  (`sha256(tenant|ref)`) and the pair index into `user_data_64` for
  cluster-side forensics.

## Environment

| Var             | Meaning                                              |
|-----------------|------------------------------------------------------|
| `TB_ADDRESSES`  | Comma-separated cluster addresses (`3001`, `host:3001,...`). Unset ⇒ **fail closed**: `NewFromEnv` returns `(nil, false, nil)` and the Postgres ledger stays the hot path. |
| `TB_CLUSTER_ID` | Cluster id as uint (default `0`, the single-node dev default). |

## Runbook: single-node dev cluster

Download the TigerBeetle release matching `tigerbeetle-go v0.17.0`
(see https://github.com/tigerbeetle/tigerbeetle/releases), then:

```sh
tigerbeetle format --cluster=0 --replica=0 --replica-count=1 ./tb-data
tigerbeetle start --addresses=3001 ./tb-data

# smoke test against the live cluster
TB_ADDRESSES=3001 TB_CLUSTER_ID=0 GOTOOLCHAIN=local \
  go test ./internal/tbledger/ -run TestSmokeRealCluster -v
```

Production requires a 3-node replicated cluster plus the AC-05 evidence
drills (`replication-3node`, `failover-drill`, `backup-restore-drill`,
`soak-test-72h`, `dual-control-export`, `ledger-replay-parity`) — see
`internal/tbgate` and TRACEABILITY.md.

## Toolchain requirement

`tigerbeetle-go` is pinned at **v0.17.0**: v0.18.x requires a Go 1.26
toolchain and this repo builds on Go 1.23. If the module graph ever
resolves `@latest`, build with `GOTOOLCHAIN=local` (and never bump the
`go` directive for this). The pin is documented in
`internal/tbledger/mapping.go`.

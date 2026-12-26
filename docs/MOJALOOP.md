# Mojaloop DFSP Connector (Wave 18)

PFAEngine operates as a **DFSP participant** on a Mojaloop hub via the
**FSPIOP API** — parties, quotes and transfers with
`application/vnd.interoperability.*` content types — so pension value
can move on interoperable instant-payment rails. All hub-settlement
postings go through the platform's **ledgerswitch backend**
(`d.moneyLedger()`), which makes **TigerBeetle the primary ledger** with
the Postgres journal as shadow when `LEDGER_BACKEND=dual`.

## Why TigerBeetle settlement is the strategic fit

The Mojaloop Foundation's own central ledger ran on **MySQL** since the
project's early days, and the Foundation officially adopted
**TigerBeetle** as the migration target for the hub-side core ledger
(implementation phase 2026 — Postgres is *not* the target; see
docs/INFRA-TUNING.md). Settling our DFSP-side hub accounts on the same
ledger family the hub itself is converging on means:

- one set of settlement semantics (integer minor units, immutable
  double-entry, idempotent transfers) end-to-end;
- our AC-05 TigerBeetle gate (`internal/tbgate`, `LEDGER_BACKEND=dual`)
  covers the Mojaloop money path with zero additional machinery — the
  connector never touches a concrete `ledger.Ledger`, only the
  `ledgerswitch.Backend` interface.

## Architecture

```
        Mojaloop Hub (external)                PFAEngine (DFSP)
  ┌───────────────────────────┐   FSPIOP   ┌────────────────────────────┐
  │ parties / quotes /        │ ─────────► │ member-svc                 │
  │ transfers                 │            │  internal/mojaloop.Engine  │
  │  PUT /transfers/{id}      │ ◄───────── │    │                       │
  │  callbacks                │            │    ▼ ledgerswitch.Backend  │
  └───────────────────────────┘            │  TigerBeetle (primary)     │
        ▲ dev loopback                     │  Postgres journal (shadow) │
  ┌─────┴──────────────┐                   │  mojaloop_transfer (0037)  │
  │ cmd/mojaloop-sim   │                   └────────────────────────────┘
  └────────────────────┘
```

- **Engine**: `internal/mojaloop` — state machine, idempotency, JWS and
  fulfil seams, hub client, Postgres write-through + DB-wins restore.
- **Routes**: `cmd/member-svc/routes_mojaloop.go` — hub-facing public
  mount (JWS-verified) plus staff status/payout.
- **Simulator**: `cmd/mojaloop-sim` — local hub for dev/compose/e2e.
- **Durable anchor**: `mojaloop_transfer`
  (db/migrations/0037_mojaloop.sql) — idempotency + rehydration; the
  money truth stays in the WORM ledger.

## Settlement mapping (FSPIOP state → Dr/Cr → TigerBeetle semantics)

DFSP-scoped accounts (opened idempotently at boot on **both** engines
via the backend):

| Account | Type | Role |
|---|---|---|
| `mojaloop-hub-clearing:{dfsp}` | ASSET | funds owed by / settled through the hub |
| `mojaloop-hub-payable:{dfsp}` | LIABILITY | reserved outbound payouts awaiting settlement |
| `member-rsa:{member}` | LIABILITY | member RSA (existing platform convention) |

| FSPIOP flow | Ledger entry | Ref (idempotency) | Transfer state |
|---|---|---|---|
| Inbound transfer (payee) — POST /transfers committed | Dr `mojaloop-hub-clearing:{dfsp}` / Cr `member-rsa:{member}` | `mojaloop:in:{transferId}` | RECEIVED→COMMITTED |
| Outbound payout (payer) — reserve | Dr `member-rsa:{member}` / Cr `mojaloop-hub-payable:{dfsp}` | `mojaloop:out:{transferId}` | RESERVED |
| Hub callback COMMITTED — settle | Dr `mojaloop-hub-payable:{dfsp}` / Cr `mojaloop-hub-clearing:{dfsp}` | `mojaloop:out:{transferId}:settle` | COMMITTED→SETTLED |
| Hub callback ABORTED — reversal | Dr `mojaloop-hub-payable:{dfsp}` / Cr `member-rsa:{member}` | `mojaloop:out:{transferId}:reversal` | ABORTED→REVERSED |
| Hub unreachable on payout | immediate reserve reversal (same ref as above) | `mojaloop:out:{transferId}:reversal` | RESERVED→ABORTED→REVERSED |

TigerBeetle semantics: every posting is a balanced two-legged transfer
with the ref as the idempotency key (a replayed callback re-derives the
same ref and never double-posts — the journal ref-scan guards it);
terminal rows (SETTLED/REVERSED) are WORM-frozen in Postgres by the
`reject_mojaloop_terminal_mutation` trigger, matching TB's immutable
transfer semantics.

## FSPIOP coverage matrix

| Capability | Status | Notes |
|---|---|---|
| GET /parties/{type}/{id} | **Implemented** | MSISDN/BUSINESS/PERSONAL → ACTIVE RSA; fail-closed 404 (3204) |
| POST /quotes | **Implemented** | NGN-only (400/3100), amount > 0, zero payee fee |
| POST /transfers (payee receive) | **Implemented** | idempotent by transferId; fulfil/condition seam |
| PUT /transfers/{id} (payer callback) | **Implemented** | COMMITTED→SETTLED / ABORTED→REVERSED, idempotent |
| GET /transfers/{id} (status) | **Implemented** | staff read |
| JWS request signing (FSPIOP-Signature, Ed25519) | **Implemented (seam)** | fail-closed in hub mode; bypassed (loud log) in simulator mode |
| POST /bulkTransfers (payee receive) | **Implemented (Wave 20)** | ALL-OR-NOTHING: every item validated before the first posting; items post through the SAME ledger path (Dr mojaloop-hub-clearing / Cr member-rsa, ref `mojaloop:in:{transferId}`); idempotent by bulkTransferId (identical replay → DUPLICATE; different content or an individually-posted item transferId → 409); individualTransferResults reported back |
| PUT /bulkTransfers/{id} (callback) | **Implemented (Wave 20)** | per-item outcomes applied through the existing per-transfer transitions (idempotent) |
| Bulk payout (staff batch) | **Implemented (Wave 20)** | validates all, reserves all (ref `mojaloop:out:{transferId}` per item), ONE hub call; fail-closed reversal of every reserve on hub failure; per-item fulfil/abort via the existing PUT /transfers/{id} callback |
| POST /transactionRequests (request-to-pay) | **Implemented (Wave 20)** | inbound request records PENDING after the payer RSA validates ACTIVE; idempotent by transactionRequestId; member routes list/approve/decline (OwnsRSA; staff list-all) |
| PUT /transactionRequests/{id} (callback) | **Implemented (Wave 20)** | REJECTED declines a PENDING request (idempotent); other states acknowledged |
| Member approve / decline | **Implemented (Wave 20)** | approve converts into an outbound payout through the existing payer path (fail-closed: hub unreachable → reserve reversed, request stays PENDING); APPROVED/DECLINED are both terminal (WORM) |
| Consent / OIDC account-linking (ALS) | **Deferred** | requires the hub's auth service + customer-consent UX; onboarding scope for a later wave |
| Interledger condition generation (payer) | **Deferred** | our payout flow accepts the hub callback's fulfil; full ILP quoting lands with the transaction-requests work |

## Idempotency & replay semantics

- **Receive**: `POST /transfers` is idempotent by `transferId`. A replay
  returns `200 DUPLICATE` and never double-posts; the ledger reference
  `mojaloop:in:{transferId}` is the money-side guard (journal ref-scan,
  the same convention every member-svc money path uses).
- **Fulfil callbacks**: `COMMITTED→SETTLED` and `ABORTED→REVERSED` are
  applied at most once; a callback replay against a terminal state is a
  `DUPLICATE` no-op. The repo's `MarkState` (`UPDATE ... WHERE state =
  <from>`) makes a racing replay a DB-level no-op, and the WORM trigger
  rejects any mutation of terminal rows.
- **Payout**: the reserve is posted **before** the hub call; a hub
  failure reverses it immediately (fail-closed — reserved kobo never
  strands on `mojaloop-hub-payable`).
- **Restore**: `Engine.Restore` rehydrates per tenant with DB-wins-per-
  transfer semantics (matching `internal/accrued`/`instant_topup`), so a
  hub callback for a pre-restart payout still settles.
- **ILP condition persistence (Wave 19)**: the ILP condition recorded at
  transfer creation and the fulfil observed at commit/settle are persisted
  in `ilp_condition` / `ilp_fulfil` (db/migrations/0038_mojaloop_condition.sql),
  so hub-mode fulfil verification (`HashFulfilVerifier`, fail-closed) checks
  the PERSISTED condition and survives restarts. Rows written before 0038
  carry NULL: `Engine.Restore` falls back to the in-memory condition for
  those legacy rows (DB-wins is preserved for any row that has a persisted
  condition).
- **Bulk + transaction-request persistence (Wave 20)**:
  db/migrations/0039_mojaloop_bulk.sql adds the nullable
  `bulk_transfer_id` anchor to `mojaloop_transfer` plus the `mojaloop_bulk`
  batch table (tenant+bulkTransferId PK, item_count, content-hash replay
  contract, COMMITTED terminal WORM) and the `mojaloop_txn_request` table
  (tenant+txnRequestId PK, PENDING→APPROVED|DECLINED, both terminal WORM;
  APPROVED links the payout `transfer_id`). `Engine.Restore` rehydrates
  both with the same DB-wins-per-record semantics, so a replayed bulk or
  a pending request survives restarts.

## Security model

- **JWS seam** (`JWSVerifier`): hub-facing routes are mounted publicly
  (the hub cannot hold a bearer token) but every request carries an
  `FSPIOP-Signature` compact JWS (EdDSA/Ed25519 over the request body).
  Hub mode **requires** `MOJALOOP_JWS_PUBLIC_KEY` — a missing key is a
  **boot-time construction error** (fail-closed, logged). Simulator
  mode bypasses checks with a loud startup warning; it must never run
  in production.
- **Currency**: NGN only — every quote/transfer with a non-NGN currency
  is rejected fail-closed (FSPIOP 3100).
- **Money**: integer kobo end-to-end (DA-03); wire amounts are decimal
  naira strings per the FSPIOP amount type and are parsed with
  `money.ParseKobo` (no floats anywhere).
- **Party resolution** is fail-closed: unknown or non-ACTIVE RSAs are
  404 (3204); quoting for an unresolvable payee is refused.
- **Staff payouts** run under the existing staff gate + dual control
  (`approved_by` must differ from the requester, mirroring the ISPO
  waiver rule) and mirror into the WORM audit chain.
- **Fraud**: committed inbound transfers feed the contribution
  fraud-feature stream hook asynchronously — the money path never
  blocks on it.

## Configuration

| Env | Required | Meaning |
|---|---|---|
| `MOJALOOP_HUB_URL` | hub mode | hub base URL; **unset → simulator/dev mode** |
| `MOJALOOP_DFSP_ID` | hub mode | our DFSP participant id (FSPIOP-Source) |
| `MOJALOOP_JWS_PUBLIC_KEY` | hub mode | hub's Ed25519 JWS public key (PEM or base64) — **fail-closed when absent** |
| `MOJALOOP_TIMEOUT` | no | hub client timeout (default `5s`) |
| `LEDGER_BACKEND` | no | `dual` puts settlement on TigerBeetle-primary |
| mojaloop-sim: `MOJALOOP_DFSP_URL`, `MOJALOOP_SIM_TENANT`, `SIM_HUB_ID` | sim | callback target / tenant header / hub id |

## Simulator quickstart

```bash
# compose: the mojaloop-sim service is already defined; point
# member-svc at it (dev only):
MOJALOOP_HUB_URL=http://mojaloop-sim:8099 \
MOJALOOP_DFSP_ID=pfaengine \
  docker compose up member-svc mojaloop-sim

# staff payout → reserve → hub accepts → callback settles:
curl -X POST localhost:8080/api/v1/benefits/bc-1/mojaloop-payout \
  -H 'X-Tenant-ID: demo' -H 'X-Role: ADMIN' -H 'X-Actor: ops-1' \
  -d '{"rsa_pin":"PEN123","amount_kobo":15000,
       "counterparty_msisdn":"2348011111111","approved_by":"ops-2"}'
# follow the transfer:
curl localhost:8080/api/v1/mojaloop/transfers/{transferId} \
  -H 'X-Tenant-ID: demo' -H 'X-Role: ADMIN'
```

In pure simulator mode (no `MOJALOOP_HUB_URL`) the engine wires the
in-process `SimHubClient` loopback: payouts settle synchronously with
the deterministic fulfilment `base64url(sha256("mojaloop-sim:" +
transferId))` — the same fulfilment `cmd/mojaloop-sim` generates.

## Production onboarding checklist

- [ ] `MOJALOOP_HUB_URL` — hub environment endpoint (scheme-registered).
- [ ] `MOJALOOP_DFSP_ID` — provisioned DFSP participant id.
- [ ] `MOJALOOP_JWS_PUBLIC_KEY` — hub's Ed25519 public key (PEM/base64);
      **boot fails without it** (never run hub mode unsigned).
- [ ] mTLS certificates for the hub connection (hub-specific PKI;
      terminates at the hub's ingress, not ours).
- [ ] Hub-side party registration for our DFSP id + settlement
      accounts mirrored in `mojaloop-hub-clearing:{dfsp}`.
- [ ] `LEDGER_BACKEND=dual` with the AC-05 gate green so settlement is
      TigerBeetle-primary.
- [ ] Confirm `MOJALOOP_TIMEOUT` against hub SLAs (default 5s).
- [ ] Verify the callback ingress: APISIX route `mojaloop-hub-fspiop`
      reaches member-svc and the staff status read stays authenticated.

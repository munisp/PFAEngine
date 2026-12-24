# FCY — Fund VII Foreign-Currency Accounts (FR-508 / BR-22)

PenCom's diaspora push lets Nigerians abroad save into their RSA in foreign
currency. PFAEngine splits that story in two, deliberately:

| Flow | Package | Denomination | Purpose |
|---|---|---|---|
| Diaspora remittance | `internal/diaspora` | USD/GBP/EUR **converted** to kobo at a booked FX rate | Retail remittance that lands in the member's **naira** RSA |
| Fund VII FCY account | `internal/fcy` (+ `cmd/member-svc/fcy.go`) | **USD end to end** — never converted | Fund VII foreign-currency RSA with PenCom withdrawal rules |

Fund VII accounts hold foreign-currency value. There is **no silent
currency conversion anywhere in the FCY flow**; conversion is out of scope
(the diaspora engine is the only FX-booking path, and it converts at an
explicitly set rate).

## Engine rules (`internal/fcy`)

- Amounts are integer **US cents** (`fcy.Cents`, never floats).
- Contributions split **60% retirement / 40% contingent** (integer split,
  remainder to retirement).
- Withdrawals come from the **contingent balance only**, are capped at
  **2 per rolling year**, and the first withdrawal requires **6 months of
  seasoning** from account opening.
- Contributions **strictly above $10,000** are NFIU-reportable
  (`fcy.NFIUReportable`) — the API response flags them
  (`nfiu_reportable: true`) and an audit record is written (the 24-hour
  NFIU filing itself is an ops/compliance process).
- Account + return state survives restarts via write-through snapshots
  (`persist.Sink`, kinds `fcy.account` / `fcy.return`) and the member-svc
  restore map.

## HTTP surface (`cmd/member-svc`, all under `/api/v1`)

| Method | Path | Auth | Notes |
|---|---|---|---|
| POST | `/members/{id}/fcy/account` | staff | Open Fund VII account; idempotent re-open returns 200 |
| POST | `/members/{id}/fcy/contributions` | staff | `amount_cents`, optional `tx_id`; 201 posted / 200 duplicate replay |
| POST | `/members/{id}/fcy/withdrawals` | staff | Engine rules enforced; 422 `WITHDRAWAL_REJECTED` on rule violation |
| GET | `/members/{id}/fcy/balance` | staff or member self-service (`OwnsRSA`) | Engine split + ledger projection |
| GET | `/members/{id}/fcy/statement?period=YYYY-MM` | staff or member self-service | Ledger-derived opening + transactions (USD cents) |
| POST | `/fcy/returns` | staff / worker service token | Initiate the BR-22 return of an uncreditable contribution; 409 on duplicate ref |
| GET | `/fcy/returns/{ref}` | staff / worker service token | Read-back probe (`INITIATED` \| `RETURNED`) |

Member self-service reads use the Wave-6 claims scoping: non-staff
callers must hold the member's RSA in their login-resolved `rsa_ids`
claim (or the legacy subject == member-ID dev convention); unknown
linkage fails closed with 403.

## Ledger wiring (multi-currency, no conversion)

The shared ledger is currency-agnostic integer minor units; USD accounts
carry **cents** in the same `money.Kobo`-typed posting fields, with
`Account.Currency = "USD"` as the denomination marker. Naira accounts
(kobo) and USD accounts (cents) never mix in one journal entry.

| Ledger account | Type | Currency | Purpose |
|---|---|---|---|
| `fcy-custody-usd:{tenant}` | ASSET | USD | Custodial FCY cash per tenant |
| `fcy-usd:{memberID}` | LIABILITY | USD | Member's Fund VII balance |
| `fcy-unapplied-usd:{tenant}` | LIABILITY | USD | Uncreditable receipts awaiting the BR-22 return |

Money movements (fail-closed, idempotent):

- **Contribution**: debit `fcy-custody-usd:{tenant}`, credit
  `fcy-usd:{memberID}`.
- **Withdrawal**: debit `fcy-usd:{memberID}`, credit
  `fcy-custody-usd:{tenant}` (cash paid out).
- **Return (BR-22)**: debit `fcy-unapplied-usd:{tenant}`, credit
  `fcy-custody-usd:{tenant}`. The corresponding uncreditable **receipt**
  credits the same liability when booked (custodian notification is out
  of scope); until then the liability/custody pair can run negative —
  that is the documented marker of a return posted ahead of its receipt
  booking and is reconciled by ops.

Idempotency references are deterministic: `fcy:{tenant}|{account}|{txid}`
(the ledger journal is the idempotency store — a replay with the same
`tx_id` is a read-back no-op, never a double posting). Callers that need
replay-safe idempotency **must** pass `tx_id`; when omitted the service
generates a unique one (each retry is then a genuinely new transaction).

The engine mutation and the ledger posting are atomic: the posting runs
inside the engine lock (`Engine.Contribute` / `Engine.Withdraw` /
`Engine.InitiateReturn` take a `post` callback), so a posting failure
leaves the account untouched and a rule violation never reaches the
ledger.

## Temporal: FCYReturnWorkflow + InitiateFCYReturn (BR-22)

`FCYReturnWorkflow` drives the 48-hour return window for an uncreditable
FCY contribution: `InitiateFCYReturn` → durable 48 h timer awaiting the
`fcy-returned` signal → `RaiseFCYSLAAlarm` on breach.

Since Wave 7 the `InitiateFCYReturn` activity is a real HTTP call
(previously a structured-log stub):

- `POST $MEMBER_SERVICE_URL/api/v1/fcy/returns` with `{ref, amount_cents}`
  (service token via `internal/svctoken` when configured).
- Retry classification follows the Wave-6 convention: **4xx is
  non-retryable** (`temporal.ApplicationError`), **5xx/network is
  retryable** (Temporal backoff).
- Fail-closed money step with **read-back idempotency**: on a 4xx (e.g.
  409 `FCY_RETURN_EXISTS` from a duplicate delivery) the activity reads
  back `GET /api/v1/fcy/returns/{ref}` and treats state
  `INITIATED`/`RETURNED` as success — at-least-once execution is
  exactly-once safe. The service-side idempotency key is the ledger
  reference `fcy:{tenant}|returns|{ref}`.
- Zero-value `Activities{}` (empty base URLs) remains the structured-log
  stub mode for the workflow testsuite and local dev without services.

## Verification

- `go test ./internal/fcy ./internal/workflow ./cmd/member-svc` — engine
  rules, snapshot round-trip, handler auth/idempotency, activity retry
  classification + read-back replay.
- OpenAPI contract: every route above is documented in
  `api/openapi.yaml` (`TestOpenAPIContract`).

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

## PenCom Foreign Currency Pension Contributions Guidelines (Sep 2025)

Wave 8 aligned the engine with the published guideline. Rule → code map:

| Guideline rule | Where |
|---|---|
| Contributions split **60% contingent / 40% retirement** (integer, remainder to retirement) | `internal/fcy/fcy.go` `Account.Contribute` |
| **6-month minimum holding period** before **any** withdrawal | `Account.seasoned`, enforced by `Withdraw` + `WithdrawRetirement` |
| **Max 2 withdrawals per rolling year** (shared across both sub-balances) | `MaxWithdrawalsPerYear`, shared `WithdrawalsThisYear` counter |
| **1-month pre-retirement notice** before retirement sub-balance withdrawals | `Account.RecordRetirementNotice` / `WithdrawRetirement` (`ErrRetirementNotice` / `ErrNoticeImmature` → HTTP 422) |
| Inflows **> US$10,000 reported to NFIU** within 24h | `NFIUReportable` (unchanged); surfaced in the report rendition |
| Contributions **credited within 24h or returned within 48h** | Wave-7 return window (`Engine.InitiateReturn` + `FCYReturnWorkflow`) — unchanged |
| **Tax on income if withdrawn within 5 years** of the first contribution; **PFC remits within 21 days** | `Account.earlyWithdrawalTax` / `recordTax` (`TaxRemittance`); rate hook `internal/regx.FCYEarlyWithdrawalTaxMille` |
| **Daily + monthly USD reports to PenCom** | `internal/reporting/fcy_usd.go` + job route `POST /api/v1/jobs/fcy-usd-report` |
| **Source-account binding**: NRNOA (diaspora) / Domiciliary (resident) | `fcy.Source` / `Account.checkSource` (`ErrSourceMismatch` → HTTP 422) |
| **FCDF investment limits**: 20% of global fund, BBB rating floor, naira-hedging gate | `internal/fcy/fcdf.go` `ValidateFCDF` |

## Engine rules (`internal/fcy`)

- Amounts are integer **US cents** (`fcy.Cents`, never floats).
- Contributions split **60% contingent / 40% retirement** (integer split,
  remainder to retirement). The first contribution stamps
  `FirstContributionAt`, anchoring the 5-year early-withdrawal tax window.
- **Withdrawals** (contingent): 6-month minimum holding period from
  account opening applies to **any** withdrawal; max **2 per rolling
  year** shared across both sub-balances.
- **Retirement withdrawals**: additionally require a recorded **1-month
  pre-retirement notice**; the withdrawal consumes the notice.
- **Early-withdrawal tax**: any withdrawal within **5 years** of the
  first contribution assesses tax on income at a flat rate (permille of
  the withdrawal amount) resolved by `regx.FCYEarlyWithdrawalTaxMille()`
  — env `FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE`, default **100 (10%)**,
  a documented PLACEHOLDER pending the gazetted PenCom rate. Each
  assessment records a `TaxRemittance` due **21 days** after the
  withdrawal; remittance is confirmed via the `.../remitted` route and
  the outstanding set feeds the PenCom rendition. **Wave 9: the tax is
  withheld at payout** — the ledger entry debits the member the GROSS
  amount, credits the USD custody asset only the NET (gross − tax) that
  leaves, and credits the withheld tax to **`fcy-tax-payable:{tenant}`**
  (USD LIABILITY) in the SAME entry, so the journal always reconciles
  **gross = net + tax**. The `TaxRemittance` record links the withholding
  entry via `ledger_ref` (the deterministic `fcy:{tenant}|{acct}|{txid}`
  reference); the PenCom rendition reads the tax leg directly off the
  entry (legacy pre-withholding entries fall back to the
  remittance-record match).
- **Source-account binding**: the account binds an NRNOA (diaspora) or
  Domiciliary (resident) source account (`source_type` + `source_ref`)
  at open or on the first source-carrying contribution. Once bound,
  contributions from a different (or missing) source are rejected
  (422 `SOURCE_MISMATCH`) **before** the ledger is touched.
- Contributions **strictly above $10,000** are NFIU-reportable
  (`fcy.NFIUReportable`) — the API response flags them
  (`nfiu_reportable: true`) and an audit record is written (the 24-hour
  NFIU filing itself is an ops/compliance process).
- Account + return state survives restarts via write-through snapshots
  (`persist.Sink`, kinds `fcy.account` / `fcy.return`) and the member-svc
  restore map.

## PenCom USD rendition (`internal/reporting/fcy_usd.go`)

The **daily** (`FCY-USD-DAILY`) and **monthly** (`FCY-USD-MONTHLY`) USD
reports aggregate, per tenant and window: account counts and closing
retirement/contingent balances, window inflow/outflow counts and amounts,
NFIU-reportable lodgments, BR-22 return activity, early-withdrawal count
and tax assessed, and the outstanding/remitted 21-day tax remittances.
The generator is pure and deterministic — the job route feeds it ledger
journal events + engine snapshots; the report serializes as JSON plus a
deterministic two-line CSV. When the blob store is configured, both
artifacts persist under `blobstore.Key(tenant, CODE-period, json|csv)`
(idempotent overwrite per period).

Scheduling: the job route is registered in `cmd/scheduler` as
`fcy-usd-report` (`SCHED_FCY_USD_REPORT`, default `37 1 * * *` — daily
01:37) and `fcy-usd-report-monthly` (`SCHED_FCY_USD_REPORT_MONTHLY`,
default `47 2 1 * *` — monthly on the 1st at 02:47).

## FCDF investment limits (`internal/fcy/fcdf.go`)

`ValidateFCDF(globalFundCents, investedCents, holdings)` enforces the
FCDF (Foreign Currency Dollar Fund) rule set compactly inside `internal/fcy`
(`internal/investment` is the naira engine, owned separately):

- FCDF invested ≤ **20%** of the global fund value.
- Every holding rated **BBB or better** (BBB- and above passes; sub-floor
  or unrated fails).
- Any **naira (NGN)** holding must be **hedged** back to USD.

Returns the full violation list (`GLOBAL_LIMIT` / `RATING_FLOOR` /
`HEDGING_GATE`); empty = compliant.

## HTTP surface (`cmd/member-svc`, all under `/api/v1`)

| Method | Path | Auth | Notes |
|---|---|---|---|
| POST | `/members/{id}/fcy/account` | staff | Open Fund VII account; idempotent re-open returns 200; optional `source_type`/`source_ref` binding |
| POST | `/members/{id}/fcy/contributions` | staff | `amount_cents`, optional `tx_id`, `source_type`/`source_ref`; 201 posted / 200 duplicate replay / 422 source mismatch |
| POST | `/members/{id}/fcy/withdrawals` | staff | Contingent withdrawal; 422 `WITHDRAWAL_REJECTED` on rule violation; response carries `tax_remittance` |
| POST | `/members/{id}/fcy/retirement-notice` | staff | Records the 1-month pre-retirement notice (201 + `matures_at`) |
| POST | `/members/{id}/fcy/retirement-withdrawals` | staff | Retirement withdrawal; requires matured notice (consumed); 422 otherwise |
| POST | `/members/{id}/fcy/tax-remittances/{taxId}/remitted` | staff | Marks the PFC's 21-day tax remittance completed; idempotent |
| GET | `/members/{id}/fcy/balance` | staff or member self-service (`OwnsRSA`) | Engine split + ledger projection |
| GET | `/members/{id}/fcy/statement?period=YYYY-MM` | staff or member self-service | Ledger-derived opening + transactions (USD cents) |
| POST | `/fcy/returns` | staff / worker service token | Initiate the BR-22 return of an uncreditable contribution; 409 on duplicate ref |
| GET | `/fcy/returns/{ref}` | staff / worker service token | Read-back probe (`INITIATED` \| `RETURNED`) |
| POST | `/jobs/fcy-usd-report?kind=daily\|monthly&period=…` | staff | PenCom daily/monthly USD rendition (JSON + CSV) |

Member self-service reads use the Wave-6 claims scoping: non-staff
callers must hold the member's RSA in their login-resolved `rsa_ids`
claim (or the legacy subject == member-ID dev convention); unknown
linkage fails closed with 403.

## Fund VII in the funds registry (Wave 9, G11)

`internal/funds.SeedStandard` registers FUND_VII alongside Funds I–VI:
`Currency = "USD"`, NAV series in **USD cents per unit** (price basis,
never a conversion), so the fund appears in `/v1/funds/performance` once
its first USD NAV is published — returns are computed and published in
USD terms (`internal/returns` `DailyValuationCcy("USD")`; the return
series is a USD series end to end). Unitization into FUND_VII is gated by
the FCY account rules above (source binding, seasoning, withdrawal caps)
before it reaches the registry; `DefaultFund` never auto-assigns it.
See `docs/WAVE9-APA-CSSA-FUNDVII.md`.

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
- **Withdrawal** (contingent or retirement): debit `fcy-usd:{memberID}`,
  credit `fcy-custody-usd:{tenant}` (cash paid out).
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
`Engine.WithdrawRetirement` / `Engine.InitiateReturn` take a `post`
callback), so a posting failure leaves the account untouched and a rule
violation never reaches the ledger.

## Temporal: FCYReturnWorkflow + InitiateFCYReturn (BR-22)

`FCYReturnWorkflow` drives the 48-hour return window for an uncreditable
FCY contribution: `InitiateFCYReturn` → durable 48 h timer awaiting the
`fcy-returned` signal → `RaiseFCYSLAAlarm` on breach.

The `InitiateFCYReturn` activity is a real HTTP call:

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

- `go test ./internal/fcy ./internal/regx ./internal/reporting ./internal/workflow ./cmd/member-svc` — engine
  rules, snapshot round-trip, handler auth/idempotency, rendition,
  activity retry classification + read-back replay.
- OpenAPI contract: every route above is documented in
  `api/openapi.yaml` (`TestOpenAPIContract`).

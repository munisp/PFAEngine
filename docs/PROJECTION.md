# PROJECTION — G8 Programmed-Withdrawal Sustainability Simulator

`GET /api/v1/members/{id}/retirement-projection?monthly_contrib_kobo=N&years=M`
(member-svc; staff or OwnsRSA self-service — Wave-6 pattern).

Answers the member's question: **"what monthly pension can my RSA sustain?"**
Engine: `internal/advisory` (`SimulateWithdrawal`), integer kobo only, no
floats, fully deterministic — identical inputs always produce identical kobo.

## Response

```json
{
  "sustainable_monthly_kobo": 11842037,
  "depletion_age": 75,
  "assumptions": { "real_return_bps": 200, "inflation_bps": 1500, "life_expectancy_years": 25 },
  "projection": [
    { "year": 1,  "age": 36, "balance_kobo": 566042113, "annual_draw_kobo": 0 },
    { "year": 11, "age": 46, "balance_kobo": 2500133771, "annual_draw_kobo": 14210444 },
    { "year": 35, "age": 75, "balance_kobo": 0, "annual_draw_kobo": 109843920 }
  ]
}
```

`life_expectancy_years` is the **drawdown horizon** — the number of
post-retirement years the money must last (life-expectancy anchor age minus
retirement age, minimum 1). Projection rows are 1-based year offsets: rows
1..years are the accumulation phase (`annual_draw_kobo` = 0); the remaining
rows are the drawdown phase up to the horizon.

## Method

1. **Accumulation** — current RSA balance (from the ledger) plus the fixed
   monthly contribution compounds monthly at the **nominal** annual return
   until retirement (current age from the registry DOB + `years`).
2. **Drawdown (programmed withdrawal, PRA 2014 s.7(1)(a))** — the pot earns
   the nominal return and the member draws an **inflation-indexed** annual
   amount (constant REAL terms — preserves purchasing power under naira
   inflation). The sustainable draw is the maximum first-year annual draw
   whose year-end balance never goes negative before the horizon (binary
   search on integer kobo); the monthly pension is draw/12.
3. **Nominal composition is exact**: `nominal_bps = real + infl +
   real*infl/10000` (i.e. (1+r)(1+i)−1), not a linear approximation.

## Assumptions (documented defaults)

| Assumption | Default | Env override | Rationale |
|---|---|---|---|
| `real_return_bps` | 200 (2%) | `PROJECTION_REAL_RETURN_BPS` | Conservative long-run real return for a PenCom multi-fund RSA (Fund II) net of fees. |
| `inflation_bps` | 1500 (15%) | `PROJECTION_INFLATION_BPS` | Nigerian CPI planning assumption. |
| life-expectancy anchor | age 75 | `PROJECTION_LIFE_EXPECTANCY_AGE` | `internal/benefit`'s programmed-withdrawal rules (`ProgrammedWithdrawalSchedule`) accept an external term and ship no mortality table, so this is a documented constant (PenCom's programmed-withdrawal template spans ~25 years post age 50). Horizon = anchor − retirement age (min 1). |

Invalid env values are ignored (the defaults keep the simulator
deterministic).

## Errors

| Code | HTTP | Meaning |
|---|---|---|
| `BAD_YEARS` | 400 | `years` missing or not a positive integer |
| `BAD_AMOUNT` | 400 | `monthly_contrib_kobo` not a non-negative integer |
| `FORBIDDEN` | 403 | non-staff caller does not own this member record |
| `NOT_FOUND` | 404 | unknown member |
| `BAD_DOB` | 422 | member DOB missing / not YYYY-MM-DD (age is required) |

# ONE-VIEW — G10 Consolidated Retirement View

`GET /api/v1/members/{id}/retirement-view` (member-svc; staff or OwnsRSA).

```json
{
  "rsa":    { "balance_kobo": 420013700, "fund_id": "FUND_II", "fund_name": "RSA Fund II (Default ≤49)" },
  "fcy":    { "balance_cents": 1234567, "currency": "USD" },
  "legacy": [ { "scheme": "AES", "entitlement_kobo": 25000000, "note": "AES balance confirmed by custodian" } ],
  "nsitf_credit_kobo": 1200000,
  "total_kobo": 446213700,
  "total_note": "Naira-denominated items only … FCY (USD) balance is EXCLUDED …"
}
```

* **rsa** — naira RSA balance from the ledger + fund id/name (standard
  PenCom multi-fund names; `UNASSIGNED` until the RSA is opened).
* **fcy** — Fund VII FCY (USD) sub-balance in cents, or `null`. **Never
  converted to naira** (no sanctioned planning rate; a notional conversion
  would misstate the position under the Sep-2025 FCY guidelines), so it is
  excluded from `total_kobo` and reported in its own currency.
* **legacy** — AES/CPFA/ABS entitlement lines from the legacy read model
  (`internal/legacy` ViewStore; ingestion from the scheme-migration tooling
  is a follow-up wave).
* **nsitf_credit_kobo** — recognized pre-2004 NSITF credit (BR-28).
* **total_kobo** — RSA + legacy entitlements + NSITF credit (naira only).

# TRACKING — G14 Where-is-my-transfer

`GET /api/v1/transfers/{id}/tracking` (member-svc; staff or OwnsRSA on the
transfer's RSA id).

The RTS state machine lives in transfer-svc (`cmd/transfer`,
`internal/transfer`); member-svc owns the member-facing route and proxies
the transfer read (`TRANSFER_SVC_URL`; unconfigured → `503
RAIL_UNCONFIGURED`, fail-closed), then projects the member-facing view with
`transfer.TrackingOf`:

```json
{
  "transfer_id": "trf-7",
  "status": "SUBMITTED_TO_RTS",
  "quarter": "2026-Q1",
  "etd": "2026-03-31T00:00:00Z",
  "milestones": [
    { "at": "2026-01-15T10:00:00Z", "status": "INITIATED", "note": "RSA transfer initiated to PFA-B" },
    { "at": "2026-01-15T10:00:00Z", "status": "VALIDATED", "note": "Validated against the 365-day rule and PenCom records" },
    { "at": "2026-01-20T08:00:00Z", "status": "SUBMITTED_TO_RTS", "note": "Submitted to PenCom's RSA Transfer System; settles on the Effective Transfer Date 2026-03-31 (2026-Q1)" }
  ]
}
```

The ETD/quarter of a transfer not yet submitted to a cycle is an **estimate**
for "now" (`EffectiveTransferDate`, FR-509); once submitted, the persisted
ETD/quarter are reported verbatim. The machine journals timestamps only for
initiation, the ETD and settlement; intermediate transitions anchor on the
last known timestamp (documented in `internal/transfer/tracking.go`).

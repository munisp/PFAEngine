# RAILS — G9 Instant PPP/VC Top-Up Rails

`POST /api/v1/contributions/instant` (member-svc; staff or OwnsRSA on
`member_id`). Lets informal-sector and voluntary members top up their RSA
instantly from familiar Nigerian payment channels — small, ad-hoc amounts
suited to volatile incomes.

## Request

```json
{ "member_id": "per-000042", "amount_kobo": 250000, "rail": "paystack", "idempotency_key": "client-uuid-1" }
```

* `rail`: `paystack` | `opay` | `nip`
* `amount_kobo`: integer kobo, > 0, ≤ **₦5,000,000** (500,000,000 kobo
  single-lodgment cap). A lodgment of exactly ₦5m is allowed but flagged
  `efcc_reportable: true` — voluntary contributions ≥ ₦5m are reportable to
  the EFCC per the Jun-2024 VC circular. Larger amounts route through the
  employer/bank-transfer flow.
* `idempotency_key` (optional): the same member + amount + key always
  returns the same `reference` without re-calling the rail. The reference
  is a deterministic SHA-256 fold of `tenant|member|amount|key`, so the
  guarantee survives restarts.

## Response (201; 200 + `"duplicate": true` on replay)

```json
{
  "reference": "inst-9f2c…",
  "rail": "paystack",
  "authorization_url": "https://checkout.paystack.com/xyz",
  "status": "PENDING",
  "efcc_reportable": false,
  "amount_kobo": 250000,
  "settlement_note": "PENDING: settlement posts on the existing recon/settlement flow …"
}
```

Exactly one instruction field is present per rail:

| Rail | Field | What the member does |
|---|---|---|
| `paystack` | `authorization_url` | Opens Paystack's hosted checkout (card / bank transfer / USSD rendered by Paystack). |
| `opay` | `ussd_code` | Dials the USSD code — OPay's mass-market channel for savers without data. |
| `nip` | `nip_instruction` | Transfers the exact amount from any bank app to the PFA's NIP collection account, quoting the `session_id` as narration; NIBSS settles instantly. |

## Confirmation model

The response is **PENDING**: the PFA moves no money. Two confirmation
paths exist, and both are live:

- **Signed rail callbacks (Wave 10)** — `POST /api/v1/webhooks/instant-rails`
  (`cmd/member-svc/routes_webhooks.go`): a public but signature-verified
  endpoint keyed by `INSTANT_RAIL_WEBHOOK_SECRET`
  (`X-InstantRail-Signature: sha256=<hex HMAC-SHA256(body)>`). Unsigned or
  mis-signed callbacks are 401; an unset secret fails closed with 503.
  A CONFIRMED settlement posts the member-RSA credit under the idempotent
  ledger reference `instant:{rail-reference}`; `event_id` replays are
  duplicate no-ops and amount/state conflicts are 409.
- **Recon fallback (Wave 9)** — when the member pays, the credit lands on
  the custodian statement and the **existing recon/settlement flow**
  matches it against the rail reference (for NIP, the deterministic
  session id in the narration). This remains the safety net for anything
  the webhook missed.

The reference and `contribution.InstantTopup` record are the
idempotency/audit anchors shared by both paths.

## Adapters (`internal/vendors/rails.go`)

All adapters implement one seam and are env-configured via
`vendors.FromEnv()`; a rail with missing credentials is simply not
registered and the endpoint answers **503 `RAIL_UNCONFIGURED`** (fail-closed,
never a mock success). The HTTP seam (`Doer`) makes every adapter
unit-testable without network.

| Rail | Env | Wire |
|---|---|---|
| Paystack | `PAYSTACK_SECRET_KEY` (+ `PAYSTACK_BASE_URL`, default `https://api.paystack.co`) | `POST /transaction/initialize` — amount sent in kobo (Paystack's native NGN minor unit). |
| OPay | `OPAY_MERCHANT_ID` + `OPAY_SECRET_KEY` (+ `OPAY_BASE_URL`) | `POST /api/v1/payment/create` with the USSD pay channel; body signed HMAC-SHA512 with the merchant private key (`Authorization: Bearer <merchantId>:<hex>`). |
| NIP | `NIP_ACCOUNT_NUMBER` + `NIP_BANK_CODE` (+ `NIP_BANK_NAME`, `NIP_ACCOUNT_NAME`) | No HTTP call — a dynamic instruction on the PFA's dedicated collection account; `session_id` is a deterministic 30-digit NIBSS-style token folded from SHA-256(reference) (`NIPSessionID`). |

## Errors

| Code | HTTP | Meaning |
|---|---|---|
| `BAD_REQUEST` | 400 | bad JSON / missing `member_id` |
| `BAD_RAIL` | 400 | rail not one of paystack/opay/nip |
| `BAD_AMOUNT` | 400 | `amount_kobo` ≤ 0 |
| `FORBIDDEN` | 403 | non-staff caller topping up another member's account |
| `NOT_FOUND` | 404 | unknown member |
| `AMOUNT_CAP` | 422 | single lodgment over ₦5,000,000 |
| `RAIL_ERROR` | 502 | rail upstream failure (never charged — safe to retry with the same key) |
| `RAIL_UNCONFIGURED` | 503 | rail credentials not configured |

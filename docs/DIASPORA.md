# Diaspora Remittance-to-Pension Rail (Wave 33 Track 4)

Diaspora sponsors abroad (UK/US/EU) fund the Retirement Savings Accounts
of family members in Nigeria in **USD/GBP/EUR**. The platform locks an FX
quote, the sponsor's external funding (card/wire) confirms via an
HMAC-verified webhook, and settlement credits the beneficiary's RSA in
NGN kobo through the ledger.

## Market rationale

Nigeria received roughly **$20B/year in diaspora remittances** (World
Bank / CBN figures, consistently the largest in Sub-Saharan Africa and
~4–6% of GDP). Almost all of it is consumed, not saved: the dominant
rails (Western Union, Wise, IMTOs) terminate in cash or current accounts.
Routing even a small fraction into **pension** RSAs converts consumption
remittances into compounding retirement assets — and gives the PFA a
growth channel competitors under-serve. The rail also gives the sponsor
**FX protection**: the naira amount is locked at quote time (15-minute
window), so the beneficiary is not exposed to intra-day naira slides
between "sponsor sends $100" and "RSA is credited".

## Money flow

```
 sponsor abroad (USD/GBP/EUR)                    Nigeria
 ┌──────────────┐
 │ 1. register  │──► PENDING_VERIFICATION ──staff KYC/AML──► ACTIVE
 └──────────────┘
        │ 2. link (sponsor → beneficiary RSA), consent PENDING
        │    3. beneficiary (member) GRANTs consent (OwnsRSA-gated)
        ▼
 ┌──────────────┐   4. POST /quotes {currency, amount_cents}
 │  FX quote    │◄── rate micros locked, expires_at = now + 15 min,
 │ (15 min TTL) │    single-use quote_id
 └──────────────┘
        │ 5. POST /remittances {link_id, quote_id} ──► INITIATED (WORM row:
        │    currency, amount_cents, fx_rate_micros, ngn_kobo, ledger_ref)
        ▼
 ┌──────────────────────┐  6. card/wire settles externally
 │ card/wire processor  │──► POST /webhooks/funded {remittance_id}
 └──────────────────────┘    X-Diaspora-Signature: sha256=<HMAC(body)>
        │
        ▼  7. settlement (all-or-nothing, deterministic ref)
   LEDGER (NGN kobo):   Dr diaspora-float          15,000,000
                        Cr member-rsa:{beneficiary} 15,000,000
                        ref  = diaspora:in:{remittanceID}   (idempotent replay)
                        memo = FX details (cents @ rate micros -> kobo)
        │
        ▼  8. staff refund (optional): exact reversal, never an edit
   LEDGER:  Dr member-rsa:{beneficiary} / Cr diaspora-float
            ref = REV:diaspora:in:{remittanceID}   (ledger.Reverse semantics)
            row INITIATED/SETTLED → REFUNDED; history preserved (WORM)
```

Recurring funding: `diaspora_schedule` (WEEKLY/MONTHLY) fulfils due dates
via `RunDueSchedules` — **idempotent per (schedule, due date)** (unique
index `diaspora_remittance_sched_due_uidx` plus the in-memory scan). It
creates INITIATED rows only; funding still confirms via the webhook.

## Components

| Piece | Where |
|---|---|
| Engine (sponsors, consent links, quotes, remittances, schedules, HMAC) | `internal/diaspora` (`rail.go`, `fx.go`, `remit.go`, `schedule.go`, `rail_persist.go`) |
| Postgres repo (nil-safe, WithTenant) | `internal/store/diaspora_repo.go` |
| Schema (4 tables + immutability guards + WORM delete block) | `db/migrations/0047_diaspora.sql` |
| HTTP handlers (`*deps` methods; lead wires `apiRoutes`) | `cmd/member-svc/routes_diaspora.go` |
| Staff console | `apps/staff-portal/src/views/DiasporaOps.tsx` |

## Seams (environment)

| Env | Purpose | Fail mode |
|---|---|---|
| `DIASPORA_FX_URL` | Production FX rate feed: `GET` returns JSON `{"USD_NGN": <rate micros>, ...}` (rate micros = NGN per 1.00 FCY unit × 1e6). | Unset/unreachable → every quote **503 FX_UNAVAILABLE** (fail closed). |
| `DIASPORA_FX_STATIC` | Deterministic built-in **TEST/DEV** provider, e.g. `DIASPORA_FX_STATIC='USD:1500000000'` (1 USD = 1500.000000 NGN). Parsed first so a dev rig never hits a real feed. **NON-PRODUCTION** — labelled as such on `GET /api/v1/diaspora/fx-status`. | Malformed spec → provider unavailable (fail closed). |
| `DIASPORA_FUNDING_WEBHOOK_SECRET` | HMAC-SHA256 secret for `POST /api/v1/diaspora/webhooks/funded` (`X-Diaspora-Signature: sha256=<hex HMAC of raw body>`). | Unset → webhook **503**; bad signature → **401**. |

Quotes carry `quote_id`, `fx_rate_micros`, `ngn_kobo`, `expires_at`
(now + 15 min) and are **single-use** — a consumed or expired quote is
409.

## API surface (all under `/api/v1/diaspora`, tenant-scoped)

| Method | Path | Auth |
|---|---|---|
| POST | `/sponsors` | staff (ops intake) |
| GET | `/sponsors?status=` | staff |
| GET | `/sponsors/{id}` | staff |
| POST | `/sponsors/{id}/activate` | staff |
| POST | `/sponsors/{id}/suspend` | staff |
| POST | `/links` | staff (on sponsor instruction) |
| POST | `/links/{id}/consent` | member = beneficiary (`OwnsRSA`) or staff |
| POST | `/links/{id}/revoke` | member = beneficiary (`OwnsRSA`) or staff |
| POST | `/quotes` | staff |
| POST | `/remittances` | staff |
| POST | `/webhooks/funded` | **public, HMAC-verified** |
| POST | `/remittances/{id}/refund` | staff |
| GET | `/remittances?status=&sponsor_id=` | staff |
| POST | `/schedules` | staff |
| GET | `/schedules` | staff |
| POST | `/schedules/run?date=` | staff (ops/cron trigger) |
| GET | `/fx-status` | staff |

**Auth choice (stated):** the house member-svc stack has no public
API-key authentication surface; the rail is therefore **ops-mediated**
(staff-authed) for sponsor/link/quote/remittance actions — a future
sponsor-facing portal would sit behind the api-gateway with its own
identity. Member actions (consent grant/revoke) are gated on the verified
claims' RSA ownership (`Claims.OwnsRSA`, fail closed on empty scope).

## Compliance notes (honest)

- **Cross-border licensing is a go-live blocker, not shipped code.** A
  production rail needs an IMTO licence (or partnership with a licensed
  IMTO) for inbound remittances, CBN foreign-exchange compliance for the
  USD/GBP/EUR → NGN conversion, and source-market money-transmitter
  licensing (FCA/State MTLs/EU EMI) or a licensed payout partner. This
  codebase provides the platform-side ledger/consent/audit machinery;
  the licensed entity performing the FX and payout is an **external
  integration** behind `DIASPORA_FX_URL` and the funding webhook.
- **Sponsor KYC/AML is external.** `id_doc_ref` is an opaque reference to
  the sponsor's identity evidence held by the (future) sponsor-KYC
  provider; activation is a deliberate staff action (`PENDING_VERIFICATION
  → ACTIVE`) intended to follow that external check. Sanctions/PEP
  screening of the sponsor is not performed in-engine.
- **Beneficiary consent is mandatory and revocable.** No remittance can
  be created against a PENDING/REVOKED link (409 CONSENT_NOT_GRANTED);
  revocation stops future remittances AND fails in-flight INITIATED rows
  closed at settlement — but settled history is never rewritten (WORM;
  corrections are REFUNDED reversal rows).
- **Money truth is immutable.** `diaspora_remittance` freezes every money
  column by trigger, blocks DELETE, and anchors each settlement to a
  unique deterministic `ledger_ref` — a replayed webhook or retried
  settle can never double-credit an RSA.
- **FX transparency.** The locked rate micros and computed kobo are
  stored on the remittance row (and echoed in the ledger entry memo), so
  the effective rate applied to every remittance is auditable per row.

## Caveats / known limits

- **FX rounding floors to the kobo** (`ngn_kobo = amount_cents ×
  rate_micros / 1e6`, floor): the sub-kobo remainder stays with the
  float. A formal float-income sweep policy is an ops decision.
- **Schedules create rows at the rate available at run time** (the quote
  window model does not apply to unattended runs); an FX outage skips the
  schedule for that run (watermark held, reported via `OnError`) rather
  than guessing a rate.
- **One due date per schedule per run** — a daily runner catches up a
  lapsed schedule over successive days by design (bounded work per run).
- **Quotes are in-memory and per-replica** (15-minute TTL; never
  persisted). Multi-replica deployments must route quote → remittance
  to the same replica or share the quote store (a deliberate simplicity
  trade-off for the quote's short life).
- **Refunds are full-amount only** (exact reversal semantics); partial
  refunds would need a new remittance-kind and are out of scope.
- The pre-existing `internal/diaspora` Engine (passport-tier member
  enrolment + per-member FCY contributions) is a separate, older surface;
  this rail (`diaspora.Rail`) coexists with it and does not change it.

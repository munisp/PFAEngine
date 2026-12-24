# Wave 9 (Track B): APA KPI fees (G7), Fund VII registry (G11), CSSA policy tracking (G12)

Three SHOULD-level gaps from the Dec-2026 PenCom gap analysis. All money
is integer minor units (kobo / USD cents, DA-03), all rates basis points.

## G7 — Accredited Pension Agent (APA) KPI fee structure

PenCom's APA fee circular (Sep 2025): agent remuneration must be
KPI-conditioned on enrolment, regular contributions and contingency
withdrawals, with an annuitized performance bonus of **up to 40% of
management-based fees** on the contributions the agent mobilised.

### Where

- `internal/agents/kpi.go` — KPI measurement, band ladder, withdrawal
  gates, assessment + WORM bonus entries.
- `internal/fees/apa.go` — `MaxAPABonusPct = 40` (hard cap),
  `APABonusAccrual`, `APAManagementFeesDaily`.

### Measurement

Period: trailing calendar quarter (`YYYY-Qn`). The engine records an
append-only activity log (`RecordContribution`,
`RecordContingencyWithdrawal`) that must attach to the agent's own
mobilised book (`ErrNotMobilised` otherwise — a contribution on a
payroll-originated RSA cannot inflate an agent's KPIs).
`MeasureKPI(tenant, agent, period)` produces:

| KPI | Definition | Rounding |
|---|---|---|
| Enrolment count | new RSAs opened in the quarter | integer |
| Regular-contribution rate | distinct mobilised RSAs contributing in the period ÷ mobilised base (RSAs enrolled up to period end) | **floor** (fail-closed against the claim) |
| Contingency-withdrawal rate | contingency withdrawals in the period ÷ mobilised base | **ceiling** (fail-closed against the gate, same convention as the seclend WAM) |

### Ladder (enrolment + contribution set the band)

| Band | Thresholds (quarterly) | Fee multiplier | Bonus (% of mgmt fees) |
|---|---|---|---|
| A (stretch) | ≥100 enrolments AND contribution rate ≥70% | 1.25× | 40% (the circular maximum) |
| B (standard) | ≥25 enrolments AND contribution rate ≥40% | 1.00× | 20% |
| C (floor) | otherwise | 0.50× | 0% |

The contingency-withdrawal rate is a **gate/penalty**, not a band input:

- rate > 10% ⇒ the period's bonus is **forfeited** (multiplier kept);
- rate > 20% ⇒ bonus forfeited AND the multiplier is forced to the 0.50×
  floor — volume bought with early-leaver money is exactly what the
  circular prices out.

`AssessKPI(tenant, agent, period, managementFees, at)` measures, bands,
and — when a bonus is earned — appends a NEW WORM commission entry
(`Kind = APA_PERFORMANCE_BONUS`) annexed to the period. The ledger is
never mutated; one assessment per (agent, period) is enforced
(`ErrKPIAssessed`) so a bonus can never double-pay. The pre-G7 flat bps
origination commission is unchanged (`Kind = FLAT_ORIGINATION`; legacy
rows carry an empty kind).

### Bonus math (worked example)

Agent mobilises a book whose management-based fees for 2026-Q4 total
₦1,000,000 (sum of daily `fees.AccrueDaily` accruals on the mobilised
AUM at the fund's annual bps rate — the same machinery as every other
asset-based fee). Band A:

```
bonus = APABonusAccrual(₦1,000,000, 40)
      = money.MulKobo(100_000_000 kobo, 40, 100)
      = 40_000_000 kobo = ₦400,000        ← exactly the 40% cap
```

`APABonusAccrual` clamps any `pct` into `[0, 40]`, so no caller can
accrue above the circular cap even by mistake (`pct = 99` ⇒ ₦400,000).

### Durability / wiring note (for lead)

The agents engine has **no `persist.Sink`** — it rehydrates from
`store.InnovateRepo` via `Load*` methods (`rehydrate.go`). G7 adds
`LoadActivity` and `LoadKPIAssessment` for boot rehydration, but the
durable side is NOT wired: the lead should add `agent_activity` /
`agent_kpi_assessment` tables (or route through the snapshot store),
extend `InnovateRepo` (insert + rehydrate queries), call the loaders in
`cmd/member-svc/main.go`'s boot block, and insert rows where the new
engine methods are invoked from routes/jobs. The `agent_commission` table
also has no `kind` column — bonus rows persist fine without it, but a
`kind` column (`DEFAULT ''`) would preserve the distinction in the DB.

Route suggestions (member-svc): `POST /api/v1/agents/{id}/activity`
(contribution/withdrawal events), `POST /api/v1/agents/{id}/assess` +
`GET /api/v1/agents/assessments` (KPI results + bonus), driven by the
scheduler at quarter end.

## G11 — Fund VII in the funds registry

`internal/funds.SeedStandard` now registers **seven** funds per tenant:
FUND_I..VI (NGN) plus **FUND_VII (USD)** per the Foreign Currency Pension
Contributions Guidelines (Sep 2025).

- `FundVII = "FUND_VII"`, `Currency: "USD"`, name "Fund VII (Foreign
  Currency, USD)". Its NAV/price series is **USD price basis**: the
  `money.Kobo` price field carries integer **USD cents per unit** — a
  price basis, never a conversion. Returns for FUND_VII are computed and
  published in **USD terms**; there is no currency conversion anywhere in
  `internal/funds` or `internal/returns`.
- `DefaultFund` never auto-assigns FUND_VII (documented): Fund VII is
  opt-in via the FCY account flow. Movements into/out of it are gated
  upstream by the FCY account rules in `internal/fcy` (source-account
  binding NRNOA/domiciliary, 60/40 contingent/retirement split, 6-month
  seasoning, 2-withdrawal annual cap, early-withdrawal tax) **before**
  unitization reaches the registry.
- `/v1/funds/performance` iterates `Registry.FundIDs()`, so FUND_VII is
  included automatically **once a NAV exists**; before the first NAV its
  `Series` is empty and `Performance` errors cleanly, so the handler
  simply skips it (empty, not an error).
- `internal/returns`: `ValuationReport.Currency` (omitempty; empty = NGN)
  + `DailyValuationCcy` for USD valuations. `RollingReturn`/`TWR`/`Sharpe`
  are currency-agnostic integer series operations — a USD-cent series
  yields USD-terms returns by construction.

## G12 — CSSA (shared-services) policy tracking

PenCom's Sep-2025 circular: LPFO intra-group shared services (ICT,
infosec, HR, marketing, finance, legal, other) need arm's-length,
board-approved CSSA policies with annual review.

`internal/regfile/cssa.go` (following the seclend policy-tracker
pattern):

- `Engine.RegisterCSSA(tenant, category, counterparty, boardApprovedAt)`
  records one policy (`cssa-000001…`). Category must be recognised and
  the intra-group counterparty entity is mandatory — an arm's-length
  policy without a named counterparty is meaningless.
- Each policy carries an **annual review obligation** tracked as an
  ordinary filing (`FilingCSSAReview`, period = policy ID, due =
  `ReviewDue()` = last review / board approval + 1y), so `DueSoon`/`List`
  surface it with every other obligation.
- `RecordCSSAReview` stamps `LastReviewAt`, closes the open review
  filing, and schedules the next annual deadline.
- `CSSABreaches(tenant, now)` flags overdue reviews as
  `CSSA_POLICY_REVIEW_OVERDUE` compliance breaches. The engine is
  audit-free by design (same contract as `investment.PolicyBreaches`):
  the service layer mirrors each breach into the audit chain with action
  `cssa.policy_review_overdue` (`AuditActionCSSAReviewOverdue`).
- Policies persist via snapshot kind `regfile.cssa` (extended `Restore`,
  backward-compatible).

Wiring note (lead): scheduler job should call `CSSABreaches` daily and
append audit records; route suggestions: `POST/GET
/api/v1/regfile/cssa`, `POST /api/v1/regfile/cssa/{id}/review`.

## Tests

- `internal/agents/kpi_test.go` — Band A/B/C edges (exactly 100/99
  enrolments, 70%/40% contribution), rate rounding (floor vs ceiling),
  both withdrawal gates incl. the exactly-20% boundary, 40% cap exactness
  (fees), WORM no-double-pay, activity integrity, rehydration.
- `internal/funds/fundvii_test.go` — 7-fund seed, USD currency, no-NAV →
  empty series / clean Performance error, USD performance windows (12m
  +1000 bps on a $100→$110 ramp), unitization in USD terms, snapshot
  restore.
- `internal/returns/usd_test.go` — USD valuation + rolling return in USD
  terms.
- `internal/regfile/cssa_test.go` — register/validate, annual review
  cycle, late review clears breach, snapshot round-trip.

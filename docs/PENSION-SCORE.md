# PENSION-SCORE CREDIT PASSPORT (Wave 33 Track 5)

A consent-based **300–900 credit score** derived from a member's RSA
contribution history, exposed as a **B2B partner API** under NDPA-grade
consent.

- Training/reference side: `ml/pension_score.py` (+ `ml/pension_score_test.py`)
- Serve side: `internal/creditscore` (Go, mirrors the Python math exactly)
- Durability: `internal/store/creditscore_repo.go`, `db/migrations/0048_creditscore.sql`
- HTTP: `cmd/member-svc/routes_creditscore.go`

## Why (market rationale)

Roughly 4 in 5 Nigerian workers are informal-sector and have **no credit
bureau file** — they are credit-invisible to lenders, BNPL providers,
telcos and landlords not because they are unreliable, but because their
reliability leaves no institutional trace. Many of the same workers carry
years of **micro-pension (PPP) contribution history** under the CPS:
small, self-directed, recurring savings behaviour is exactly the
discipline signal a thin-file lender cannot otherwise see.

The pension-score credit passport turns that history into a **portable,
member-owned** credential: the member (not the PFA, not the partner)
decides who may see it, at what granularity, and for how long. The PFA
monetises verified data access (per-pull B2B pricing is a commercial
layer above this API); the member gets credit access without a payslip;
the partner gets a consented, tamper-evident, explainable score with an
audit trail that survives PenCom/NDPC examination.

## Features

All features derive from the monthly contribution series (integer kobo),
computed from the ledger journal (credits to `member-rsa:{id}` on
contribution entries). The horizon **H** runs from the first contribution
month to the as-of month inclusive. `bp` = value ×10⁴.

| Feature | Definition | Signal |
|---|---|---|
| `months_active` | count of months with ≥1 contribution | depth of history |
| `streak_max` | longest run of consecutive active months | discipline |
| `gap_count` | zero-contribution months after the first active month | interruption |
| `recency_days` | days since the last contribution | current engagement |
| `amount_cv_bp` | population coefficient of variation of active-month amounts | size stability |
| `balance_growth_slope_bp` | least-squares slope of the dense monthly series over the month index, normalised by the mean active amount | growth trend |
| `coverage_bp` | `months_active / H` (integer division) | horizon coverage |

## Scorecard

Additive point allocation (logistic-style scorecard, deliberately not a
learned model: explainable per factor, stable on thin data, auditable).
`score = clamp(300 + Σ points, 300, 900)`. **This table is the single
source of truth** and is mirrored byte-for-byte in `ml/pension_score.py`
and `internal/creditscore/creditscore.go`:

| Feature | Bins → points |
|---|---|
| months_active | ≥36:+90, ≥24:+80, ≥12:+70, ≥6:+45, ≥3:+25, ≥1:+10 |
| streak_max | ≥24:+120, ≥12:+110, ≥6:+70, ≥3:+40, ≥1:+20 |
| gap_count | 0:+50, 1:+40, ≤3:+15, ≤6:−20, ≤12:−50, else:−100 |
| recency_days | ≤45:+50, ≤90:+35, ≤180:+10, ≤365:−20, else:−80 |
| amount_cv_bp | ≤1500:+35, ≤3500:+25, ≤6000:+10, else:−10 |
| balance_growth_slope_bp | ≥500:+50, ≥0:+30, ≥−500:+10, else:−20 |
| coverage_bp | ≥9500:+170, ≥8000:+150, ≥6000:+110, ≥4000:+90, ≥2000:+35 |

### Bands

| Score | Band |
|---|---|
| 810–900 | EXCELLENT |
| 720–809 | VERY_GOOD |
| 620–719 | GOOD |
| 500–619 | FAIR |
| 300–499 | POOR |

Reference points on the synthetic population (40 seeds/archetype, as-of
2026-02-28): steady_formal **845**, growing **825**, irregular_informal
**~516**, churner **~433**, dormant **300**.

## NDPA consent design

- **Grant** (`POST /api/v1/credit-score/consents`): member grants one
  named partner a scope (`score_only` | `score_plus_history`) and a TTL
  of **1–365 days** (enforced in engine *and* a DB CHECK).
- **List** (`GET /api/v1/credit-score/consents?rsa_id=`), **revoke**
  (`POST /api/v1/credit-score/consents/{id}/revoke`) — revocable at any
  time; revocation is the *only* permitted mutation of a consent row
  (one-way `GRANTED → REVOKED`, enforced by the
  `credit_consent_update_guard` trigger; deletes are rejected).
- **Expired consent is treated as absent** — fail closed.
- Every consent change and every partner pull writes a WORM audit-chain
  record (`creditscore.consent_granted` / `consent_revoked` /
  `score_pulled` / `pull_denied`) plus, for pulls, a row in the WORM
  `credit_score_pull` table. **A pull whose audit write fails is
  refused** — no unaudited disclosure.
- Partner pull without active consent → `403 CONSENT_REQUIRED`;
  requesting `score_plus_history` under a `score_only` grant →
  `403 CONSENT_SCOPE_EXCEEDED`.
- Member self-service is claim-gated (`OwnsRSA`, Wave-6 pattern; unknown
  linkage fails closed); staff may assist.
- **Member transparency**: `GET /api/v1/credit-score/mine` returns the
  member's own score with one explanation line per factor (the points
  each feature contributed).

## Snapshots (freshness + consistency)

Scores are computed on demand from the ledger projection and persisted
to the **WORM** `credit_score_snapshot` table with an `inputs_hash`
(sha256 over the canonical contribution event list). A persisted
snapshot younger than **24h** whose inputs hash still matches is served
as-is, so partners quoting the same member within the window see a
consistent value; after the window, or when a new contribution changes
the inputs hash, a **new** snapshot row is appended (history is never
edited). Snapshot persistence failure is absorbed via `OnError` (the
value is deterministic and recomputed on the next call); consent and
pull-audit persistence failures fail closed.

## Partner authentication

`CREDITSCORE_PARTNER_KEYS="partnerA:keyA,partnerB:keyB"` — parsed once
per request, compared in **constant time**, keys never logged or
persisted beyond the in-memory map. Unset/unparseable →
`503 PARTNER_AUTH_UNSET` (fail closed); bad credentials →
`401 PARTNER_AUTH_INVALID`. **Production key issuance is an ops
process**: ops generates the key, delivers it out of band, rotates by
redeploying the env var. There is deliberately no self-service key API.

The partner route is mounted **public** in `memberPublicPath` (partners
hold API keys, not bearer tokens); authentication happens in the handler,
same pattern as the JWS-verified Mojaloop hub callbacks.

## API surface

| Method | Path | Auth |
|---|---|---|
| POST | `/api/v1/credit-score/consents` | member (OwnsRSA) or staff |
| GET | `/api/v1/credit-score/consents?rsa_id=` | member (OwnsRSA) or staff |
| POST | `/api/v1/credit-score/consents/{id}/revoke` | member (OwnsRSA) or staff |
| GET | `/api/v1/credit-score/mine?rsa_id=` | member (OwnsRSA) or staff |
| GET | `/api/v1/partner/credit-score/{rsaID}?scope=` | partner API key + active consent |

Partner pull response: `{rsa_id, partner, score, band, scope,
computed_at, consent_id, consent_expires_at}` plus `history` (monthly
lines `"2006-01: 12345 kobo"` / `"2006-01: no contribution"`) only under
`score_plus_history`.

## Cross-language parity

`ml/pension_score.py` is the training/reference side; `internal/creditscore`
is the serve side. Both implement the identical feature definitions and
scorecard table (the two tables above are copied verbatim; float work is
IEEE-754 float64 with identical operand order, truncation toward zero).
Parity is pinned by **five golden vectors** (one per archetype, fixed
seeds, as-of 2026-02-28) asserted byte-for-byte in both
`ml/pension_score_test.py` and `internal/creditscore/creditscore_test.go`.
On ANY scorecard/feature change, regenerate with
`pension_score.parity_vectors()` and update BOTH tests.

## Honest caveats

1. **Synthetic training data.** The archetype generators
   (`steady_formal`, `irregular_informal`, `dormant`, `growing`,
   `churner`) are shaped from public-domain CPS knowledge (PRA 2014 18%
   remittance, micro-pension irregularity). The calibration checks
   (steady_formal > 700, dormant < 450, archetype ordering) demonstrate
   the scorecard *ranks contribution behaviour as designed* — they are
   **not evidence of default prediction**.
2. **Real calibration needs production data**: historical contribution
   series joined to partner repayment outcomes, with a proper
   champion/challenger gate before any lending-decision use. Bin
   thresholds and weights are hand-set priors, not fitted.
3. **Regulatory posture**: lending-adjacent use may implicate CBN
   credit-bureau / open-banking guidance (consent artefacts, permissible
   purpose, dispute handling). NDPA 2023 obligations (purpose limitation,
   withdrawal, access) are engineered here (scoped time-boxed consent,
   revoke, `/mine` transparency, WORM audit) but a DPIA and NDPC
   registration review are required before production partner onboarding.
4. **Coverage limits of the signal**: only ledger-visible contribution
   credits are read (`contribution`/`FCY contribution` memos, `contrib:`
   references); off-ledger micro-pension cash and pre-migration history
   are invisible to the score. A member with no contributions is
   unscorable (`404 NO_HISTORY`) rather than scored low — absence of
   evidence is not evidence of risk.
5. **Gaming**: a member can inflate coverage with small self-funding
   contributions; partners should treat the score as *one* input. Amount
   magnitude is deliberately normalised away (relative features only) so
   low-income savers are not penalised — the trade-off is reduced signal
   about capacity.

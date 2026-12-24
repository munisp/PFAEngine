# Wave 8: PenCom securities-lending/repo circular (Sep 2025) + "I Am Alive" circular (Jul 2026)

Two regulator-driven gap closures. All money is integer kobo (DA-03), all
rates basis points.

## G5 — Securities lending & repo controls (`internal/investment/seclend.go`)

The s.9 borrowing exception (`Transaction.Repo` / `Transaction.SecLending`)
now carries the Sep-2025 circular's controls:

| Rule | Symbol(s) | Notes |
|---|---|---|
| (a) Board-approved policy to PenCom ≤90 days + annual review | `Policy`, `NewPolicy`, `Policy.SubmissionDue` (approval + `PolicySubmissionWindowDays` = 90), `Policy.ReviewDue` (last review/approval + 1y), `Policy.PolicyBreaches(now)` | Overdue obligations surface as `Breach` records (`SECLEND_POLICY_SUBMISSION_OVERDUE` — also fires when the policy was *submitted late*; `SECLEND_POLICY_REVIEW_OVERDUE`) that the audit chain captures. Deadline tracking as filings: `regfile.ScheduleSecLendPolicy` (kinds `SECLEND_POLICY_SUBMISSION`, `SECLEND_POLICY_REVIEW`) |
| (b) Repos only against designated liquid government securities | `SecurityAllowlist` (`Allow`/`Revoke`/`Allows`), `ValidateRepo` | Instrument allowlist by ID/ISIN; nil/empty list fails closed (`REPO_INELIGIBLE_SECURITY`) |
| (c) Cash-collateral reinvestment: instrument ≤90d AND WAM ≤60d | `Reinvestment`, `WAMDays`, `ValidateReinvestment` | WAM = ⌈Σ(value×days)/Σvalue⌉ — integer **ceiling** math so a true WAM of 60.4d reads as 61 and can never round down into compliance. Boundary: maturity 90 passes / 91 fails; WAM 60 passes / 61 fails |
| (d) PDMM-only counterparties + daily MTM/rate checks | `PDMMRegistry` (`Register`/`Deregister`/`ValidateCounterparty` → `NON_PDMM_COUNTERPARTY`); `MTMConfirmation`, `AssessMTM`, `Monitor.Record` | `Monitor` records every daily confirmation and assesses price tolerance (bps of the independent mark) + rate-reasonability (bps deviation) |
| (e) Breach ⇒ PFA refunds the RSA ≥300% of the price differential | `RefundInstruction`, `RefundMultiplePct` = 300 | `Amount = max(0, MarketPrice−TradePrice) × 300%` computed with `money.MulKobo(diff, 300, 100)` (exact integer ×3). A pure rate breach with no price differential still emits a zero-amount instruction so the breach is never silent |

### Refund-instruction wiring point (for lead / service layer)

`Monitor.Record(tenantID, confirmation)` returns `(RefundInstruction, bool)`.
The engine deliberately never posts to the ledger. The calling route/job
(investment service) must, on `breached == true`:

1. Post the refund as a double-entry: **Dr PFA compensation payable / Cr
   member RSA** via `internal/ledger` (same pattern as penalty credits,
   FR-501).
2. Mirror the `RefundInstruction` into the WORM audit chain (NFR-05) — the
   record is JSON-tagged for exactly this.
3. Emit a notification to the affected RSA when `RSAID != ""` (FR-503).

## G6 — "I Am Alive" circular, effective 1 Dec 2026 (`internal/retiree/liveness26.go`)

The existing 12-month + 3-month grace campaign, suspension workflow and
5-year evidence retention are unchanged; the circular adds:

| Rule | Symbol(s) |
|---|---|
| (a) PHYSICAL_OUTREACH + CENTRE channels alongside DIGITAL | `retiree.Channel` (`ChannelDigital`, `ChannelPhysicalOutreach`, `ChannelCentre`), `Register.CheckIn`, `CheckIn` evidence record (staff ID, centre ID, verifier identity, location; retained `EvidenceRetentionYears` = 5), snapshot kind `retiree.checkin` |
| (b) Exercise 2FA: RSA PIN + linked phone/email second factor | `TwoFactor`, `TwoFactorProof`, `RegisterTwoFactor`, `VerifyTwoFactor`; `CheckIn` refuses submissions unless 2FA is registered, proven (PIN **and** ≥1 linked factor), and verified within the trailing 12-month exercise window (`ErrTwoFactorRequired` / `ErrPINNotVerified` / `ErrSecondFactor` / `ErrTwoFactorStale`) |
| (c) ≥30-day pre-exercise awareness campaign | `Register.GenerateAwarenessCampaign` (fails closed below `AwarenessLeadDays` = 30), `CampaignPlan` artifact, snapshot kind `retiree.campaign` |
| (d) Live-photo validation vs PenCom DB | seam in `internal/liveness` (below) |

### Awareness campaign design

`GenerateAwarenessCampaign(tenantID, exerciseStart, now, notifySvc)`:

- Requires ≥30 days lead (`ErrCampaignLeadTime`) and a non-nil notify
  service (`ErrNotifyRequired`); any delivery error aborts so an
  under-delivered campaign can never be recorded complete.
- Registers its templates on the notify service (idempotent upsert):
  `liveness-awareness-sms` (SMS), `liveness-awareness-email` (EMAIL),
  `liveness-awareness-whatsapp` (WHATSAPP, reusing the Meta-approved
  `liveness_reminder` template name from Wave 7).
- Targets every retiree with a registered second factor: SMS + WhatsApp to
  the linked phone, email to the linked email; delivery record IDs are
  captured per channel in the artifact.
- RADIO and WEB are `Placeholder` channel entries (jingle/banner copy is
  ops-managed; notify has no such channel).
- The `CampaignPlan` is durable via the retiree snapshot pattern and
  listed with `Register.Campaigns(tenantID)`.

### Route wiring (for lead — cmd/member-svc was off-limits to this track)

Suggested routes/jobs, all thin wrappers over engine methods:

- `POST /api/v1/tenants/{tenant}/retirees/awareness-campaign`
  body `{"exercise_start":"2026-12-01"}` →
  `register.GenerateAwarenessCampaign(tenant, exerciseStart, now, notifySvc)`
  (or invoke from the scheduler's retiree-campaign job before the cycle).
- `POST /api/v1/retirees/{rsa}/liveness/check-in`
  body `{"channel":"CENTRE","centre_id":"...","verifier_id":"...","location":"..."}`
  → `register.CheckIn(...)`; DIGITAL submissions must first pass the
  active-liveness challenge (`internal/liveness`) and photo validation.
- `POST /api/v1/retirees/{rsa}/liveness/2fa` (register) and
  `POST /api/v1/retirees/{rsa}/liveness/2fa/verify` →
  `RegisterTwoFactor` / `VerifyTwoFactor` (PIN check via the member
  service's RSA-PIN machinery; phone/email OTP via notify).

## Photo validation seam (`internal/liveness/photovalidator.go`)

`PhotoValidator` is the contract the pencomrails track's PenCas client
satisfies later:

```go
type PhotoValidator interface {
    ValidatePhoto(ctx context.Context, rsaID string, photoB64 string) (score float64, matched bool, err error)
}
```

- **Fail-closed default**: `Engine.New` wires `failClosedValidator` —
  `ValidatePhoto` returns `ErrPhotoValidatorUnconfigured` until an adapter
  is attached (`Engine.SetPhotoValidator`); handlers should map that to
  503 (or 501 where unmounted).
- `DevPhotoValidator` is the deterministic dev/test implementation
  (SHA-256 reference-hash match per RSA; score 1.0 / 0.0).
- Adapter contract (documented in the file): fail-closed on any transport
  error/5xx/unexpected response; the photo passes straight through to
  PenCom and is never stored or logged; wire via
  `livenessEngine.SetPhotoValidator(pencasAdapter)`.

## Snapshots (no migration required)

New snapshot kinds ride the existing `snapshot` table (migration 0009):
`retiree.checkin`, `retiree.campaign`. `Register.Restore` handles them
additively and bumps the `chk-`/`camp-` ID sequences; snapshots written
before Wave 8 load unchanged. No new migration SQL.

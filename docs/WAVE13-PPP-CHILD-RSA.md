# Wave 13 Track B — PPP corrections + Child RSA

Scope: R2 PPP rule corrections (PenCom PPP Guidelines, Sep 2025, as
amended by Oct-2026 PenCom statements). Owner files:
`internal/micropension`, `internal/funds` (FUND_V_A/B),
`internal/member` + `internal/store/member_repo.go` +
`internal/store/micropension_repo.go`, `cmd/member-svc/routes_ppp.go`,
`db/migrations/0027_child_rsa.sql`.

## 1. PPP contingent/retirement split — CONFIGURABLE (regulatory conflict)

**UNRESOLVED CONFLICT (Oct 2026).** A law-firm summary of the Sep-2025
PPP Guidelines describes a **50% contingent / 50% retirement** split
(implemented in Wave 8 and still the default), while PenCom officials
(Oct 2026) describe **40% contingent / 60% retirement**. The gazetted
circular has not been verified. **OPS MUST CONFIRM the gazetted ratio
before go-live.**

The split is therefore configurable:

- Env var `PPP_CONTINGENT_PCT` (integer **0–100**), read once at
  member-svc boot (`pppContingentPctFromEnv`, `cmd/member-svc/routes_ppp.go`).
  The active value is logged at boot. Unset keeps the default **50**;
  out-of-range/invalid values fail safe to the default with a loud
  warning. Retirement is always `100 − contingent`, re-derived as the
  exact integer remainder.
- New PPP accounts carry the configured ratio explicitly
  (`micropension.OpenWithSplit`; `Account.ContingentSplitPct`), so a
  ratio change never silently rewrites existing accounts.
- All money math is `money.MulKobo` integer kobo
  (`micropension.SplitAmount`): contingent = MulKobo(amount, pct, 100)
  (round half away from zero), retirement = amount − contingent. The
  pair always sums exactly to the contribution. `internal/vc` mirrors
  the split through the same helper, keeping the two engines
  kobo-for-kobo identical. NOTE: this rounds the odd-kobo case up
  (101 kobo at 50% → 51 contingent / 50 retirement); Wave-8 truncation
  (50/51) is superseded.

## 2. 24-hour contingent-withdrawal payout SLA

PenCom officials (Oct 2026): PPP contingent withdrawals must be **paid
within 24 hours** of request.

- Engine (`internal/micropension`): every accepted `WithdrawContingent`
  records a `Withdrawal{ID, Amount, RequestedAt, DueAt=+24h, PaidAt,
  Breach}` on the account register. `MarkWithdrawalPaid(id, at)` settles
  the clock — paying at **exactly** due_at is ON TIME, strictly after
  latches `Breach=true`; re-marking is rejected (payout evidence never
  rewrites). Open withdrawals past due_at are **live** breaches
  (`WithdrawalRegister(now)`), never latched until settlement.
- Routes (staff): `POST /api/v1/members/{id}/micropension/withdrawals`
  (initiate), `POST /api/v1/micropension/withdrawals/{id}/paid`
  (MarkPaid; 404 unknown / 409 already paid),
  `GET /api/v1/micropension/sla-report` → `{tenant, as_of, on_time,
  late, open_breaches[], avg_hours}` computed live on read.
- Persistence: `micropension_withdrawal` (migration 0027) via
  `store.MicropensionRepo` write-through; the settle update is guarded
  on the stored row still being unpaid (a settled row never flips back).
  The SLA report reads the live engine registers; the table is the
  durable evidence store.

## 3. FUND_V_A / FUND_V_B (PPP sub-funds)

`funds.SeedStandard` now registers nine funds: I–VI (NGN), VII (USD FCY)
and the two PPP sub-funds **FUND_V_A** (conservative) and **FUND_V_B**
(growth) per the Sep-2025 PPP Guidelines — NGN price basis, flagged
`PPPOnly` in the fund metadata, never auto-assigned by `DefaultFund`,
and auto-included in performance publication exactly like FUND_VII.

## 4. Child RSA (under-18)

Parents/guardians register RSAs for minors
(`member.Registry.OpenChildRSA`; route
`POST /api/v1/members/child-rsa`, staff). Rules — all fail CLOSED:

- Guardian must exist and be an **ACTIVE adult (≥18)** member;
  adulthood is provable only from the recorded DOB — a
  missing/unparseable guardian DOB is rejected (`GUARDIAN_NOT_ADULT`).
- Child must be **<18 at opening**, provable from the DOB; a
  missing/unparseable DOB is rejected (`CHILD_NOT_MINOR`). `person.dob`
  (0001) is the DOB source — no new person column was needed.
- **Consent required**: the guardian's NDPA consent (purpose
  `child_rsa`, kyc.Service — the Wave-4 `consent_record` step, NEVER
  backfilled) must be granted, not withdrawn, and the request's
  `consent_ref` must match the consent ID
  (`guardianConsentRecorded`). The RSA persists the reference.
- The RSA is flagged `is_child` with `guardian_person_id`,
  `guardian_relationship`, `guardian_consent_ref` (migration 0027;
  `MemberRepo` Save/Load widened; Restore unchanged — DB wins).
- **Withdrawals blocked until 18**: `member.Registry.WithdrawalBlocked`
  is the single decision point (fail-closed on missing DOB). It is
  enforced on the PPP contingent-withdrawal route
  (`MINOR_WITHDRAWAL_BLOCKED`); RSA-level benefit claims
  (`internal/benefit.Submit` takes caller-supplied ageYears) must
  consult the same gate at claim intake — documented in
  `internal/member/childrsa.go`.
- Staff listing: `GET /api/v1/members/{id}/guardian-children`.

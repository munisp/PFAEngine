# Gap 4 — PenCom Regulatory Rails Integration (`internal/pencomrails`)

Connector layer for the industry rails a licensed PFA must speak:

| Rail | Purpose | Type |
|------|---------|------|
| **PENCAP** | PenCom data-recapture / enrolment (2024-2025 recapture exercise: biodata + NIN) | `PENCAPClient` |
| **RTS** | RSA Transfer System — members moving RSAs between PFAs | `RTSHub` |
| **PSSP** | Pension Service Support Provider — remittance schedule submission + status polling | `PSSPClient` |
| **PenCas** (Wave 8, Gap 2) | Unified PenCom industry-services platform (live 7 Dec 2026): RSA registration, data recapture, RSA transfers, identity/record fixes — and the channel for non-delegated s.8(2) approval applications (death benefits, depleted-RSA en-bloc claims) | `PenCasClient` |

> **Honesty flag — read before production use.** The PenCom, RTS and PSSP
> interface specifications are **industry-private bilateral documents**. Every
> wire format in this package is an **assumed layout, validate against
> PenCom/PSSP bilateral specs**. Specifically assumed:
>
> - PENCAP recapture file: pipe-delimited, `HDR|PENCAP-RECAPTURE|1.0|<count>`,
>   `REC|PIN|NIN|...` body lines, `TRAILER|<count>|<sha256-hex of body lines>`.
>   The checksum/count envelope is sound engineering regardless of final layout.
> - PENCAP response: pipe-delimited `PIN|STATUS|REASON` lines
>   (`ACCEPTED`/`REJECTED`).
> - RTS transfer file: CSV `TRANSFER_ID,PIN,FROM_PFA,TO_PFA,INITIATED_AT,STATUS`
>   (RFC3339 timestamps).
> - HTTP endpoints: `/v1/recapture`, `/v1/recapture/{batchId}/results`,
>   `/v1/transfers`, `/v1/transfers/inbound?since=…`,
>   `/v1/transfers/{id}/confirm`, `/v1/schedules`, `/v1/schedules/{ref}` —
>   all assumed paths on the rail base URLs.
> - Auth: `Authorization: Bearer <api-key>` + `X-PFA-Code: <pfa-code>` header
>   on every call (assumed scheme).
> - RSA PIN format `PEN` + 12 digits; NIN exactly 11 digits; phone E.164
>   `+234` + 10 digits. These match public NIMC/PenCom conventions but should
>   still be confirmed.

Non-negotiables that are **not** assumptions: the 12-month (365-day) transfer
eligibility rule (`CanTransfer`), the PENDING→VALIDATED→CONFIRMED|REJECTED|CANCELLED
state machine, fail-closed behaviour (missing config / non-2xx / malformed
payload / unknown status are all hard errors), and SHA-256 + record-count
integrity on recapture files.

## Files

- `recapture.go` — package doc + shared HTTP plumbing, `RecaptureRecord` +
  `Validate()`, `BuildRecaptureFile` / `ParseRecaptureFile` (checksum +
  tamper detection), `ParseRecaptureResponse`, `PENCAPClient` /
  `NewPENCAPFromEnv` (`SubmitRecapture`, `FetchResults`).
- `rts.go` — `TransferInstruction` + `Transition` state machine,
  `CanTransfer` (365-day rule), `BuildTransferFile` / `ParseTransferFile`
  (CSV), `RTSHub` / `NewRTSFromEnv` (`InitiateTransfer`, `PollInbound`,
  `Confirm`).
- `pssp.go` — `PSSPClient` / `NewPSSPFromEnv` (`SubmitSchedule`,
  `ScheduleStatus` → `ScheduleState{Status, Reason}`).
- `pencas.go` — `PenCasClient` / `NewPenCasFromEnv` (`RegisterRSA`,
  `RecaptureData`, `TransferRequest`, `IdentityFix`,
  `SubmitDeathBenefitApproval`), `PenCasReceipt`, `IdentityFixRequest`,
  `DeathBenefitApplication`, the envelope builder (ASSUMED-SPEC).
- `pencomrails_test.go` — 22 tests, all green.

## Environment variables

| Variable | Used by | Purpose |
|----------|---------|---------|
| `PENCAP_BASE_URL` | `NewPENCAPFromEnv` | PENCAP rail base URL |
| `PENCAP_PFA_CODE` | `NewPENCAPFromEnv` | This PFA's PenCom code |
| `PENCAP_API_KEY`  | `NewPENCAPFromEnv` | Bearer credential |
| `RTS_BASE_URL`    | `NewRTSFromEnv`    | RTS hub base URL |
| `RTS_PFA_CODE`    | `NewRTSFromEnv`    | This PFA's code on the RTS |
| `RTS_API_KEY`     | `NewRTSFromEnv`    | Bearer credential |
| `PSSP_BASE_URL`   | `NewPSSPFromEnv`   | PSSP base URL |
| `PSSP_PFA_CODE`   | `NewPSSPFromEnv`   | This PFA's code at the PSSP |
| `PSSP_API_KEY`    | `NewPSSPFromEnv`   | Bearer credential |
| `PENCAS_URL`      | `NewPenCasFromEnv` | PenCas platform base URL |
| `PENCAS_KEY`      | `NewPenCasFromEnv` | Bearer credential |
| `PENCAS_PFA_CODE` | `NewPenCasFromEnv` | (optional) This PFA's code on PenCas — sent as `X-PFA-Code` when set |

All `New*FromEnv` constructors **fail closed** (return an error) if any of
their mandatory variables is unset. Methods on a zero/nil client also fail
closed. Default HTTP timeout is 30 s; inject `HTTP *http.Client` to override.

## PenCas — unified PenCom platform (Wave 8, Gap 2)

PenCom migrated RSA registration, data recapture, RSA transfers and
identity/record fixes onto the unified **PenCas platform** (data migration
21 Nov–6 Dec 2026, live 7 Dec 2026). PenCas is also the channel through
which PFAs lodge the **non-delegated approval applications** under PRA 2014
s.8(2): death-benefit applications and depleted-RSA (en-bloc) benefit
claims are excluded from the delegated-approvals circular (1 Jun 2025) and
still require an explicit PenCom decision.

> **ASSUMED-SPEC — PenCom has not published PenCas API/file layouts**
> (bilateral documentation pending). The `PenCasClient` deliberately mirrors
> the PENCAP pattern: env-configured, fail-closed, Bearer + optional
> `X-PFA-Code` auth, and the SHA-256 + record-count envelope discipline.
> Everything below is an **assumption to validate against the official
> PenCas bilateral specs before production use**.

Assumed wire layout — every operation POSTs one JSON **envelope** to its
endpoint and receives a **receipt**:

```
POST {PENCAS_URL}/v1/pencas/<operation>          (assumed paths below)
Authorization: Bearer <PENCAS_KEY>
X-PFA-Code: <PENCAS_PFA_CODE>                     (only when configured)

Request:  {"header":"HDR|PENCAS-<OP>|1.0|<count>",
           "records":["REC|<pipe-delimited fields>", ...],
           "record_count":<count>,
           "sha256":"<hex sha256 of records joined with \\n>",
           "ref":"<client idempotency reference>"}

Response: {"receipt_id":"PC-2026-000123","operation":"<OP>","ref":"...",
           "status":"ACCEPTED","record_count":<count>,
           "envelope_sha256":"<echo>","received_at":"RFC3339"}
```

| Method | Assumed endpoint | Record layout (`REC\|...`) |
|--------|------------------|----------------------------|
| `RegisterRSA(ref, RecaptureRecord)` | `/v1/pencas/rsa-registrations` | `PIN\|NIN\|SURNAME\|FIRST\|MIDDLE\|DOB\|GENDER\|PHONE\|EMAIL\|EMPLOYER` |
| `RecaptureData(ref, []RecaptureRecord)` | `/v1/pencas/recaptures` | same as RegisterRSA (batch) |
| `TransferRequest(ref, pin, toPFA)` | `/v1/pencas/transfers` | `PIN\|FROM_PFA\|TO_PFA` |
| `IdentityFix(ref, IdentityFixRequest)` | `/v1/pencas/identity-fixes` | `PIN\|FIELD\|OLD\|NEW\|EVIDENCE_REF` |
| `SubmitDeathBenefitApproval(DeathBenefitApplication)` | `/v1/pencas/death-benefit-approvals` | `CLAIM_ID\|RSA\|DECEASED\|DOCTYPE\|NOK\|AMOUNT_KOBO\|DEPLETED` |

Fail-closed receipt validation (none of this is assumed away): non-2xx →
hard error; missing `receipt_id` → hard error; `status` present and not
`ACCEPTED` → hard error; an echoed `envelope_sha256` that does not match
the submitted envelope → hard error (tamper/mix-up detection).

### Death-claim wiring (Gap 4)

`benefit-svc` builds the client at boot (`NewPenCasFromEnv`) and the death
routes use it:

- `POST /v1/death-claims/{id}/pencom-submit` — flags the depleted-RSA
  (en-bloc) case against the live ledger balance, then lodges the s.8(2)
  application via `SubmitDeathBenefitApproval` and binds the rail receipt
  to the claim (`PENCOM_SUBMITTED`). **When PenCas is unconfigured the
  route answers `503 RAIL_UNCONFIGURED`** — the claim stays safely blocked
  pre-payout; there is no mock/offline submission path.
- `POST /v1/death-claims/{id}/pencom-decision` — staff record PenCom's
  decision (reference + decision date; dual control: recorder ≠ internal
  approver). Approval executes the payout; rejection is terminal.

### General-claim en-bloc gating (Wave 9, G4 follow-up)

Depleted-RSA (en-bloc) GENERAL benefit claims are likewise excluded from
the delegated-approvals circular: `benefit-svc` blocks payout instruction
fail-closed when the payout would exhaust the RSA (the shared
`death.RequiresPenComApproval(amount, live ledger balance)` detector —
amount ≤ 0 or ≥ balance). The gate lives in
`internal/benefit` (`Service.InstructPayment`):

- An en-bloc payout attempt is rejected **`409 PENCOM_APPROVAL_REQUIRED`**
  and the claim is flagged `pencom_required` — nothing posts, the claim
  stays `APPROVED`.
- Staff record PenCom's decision on the claim via
  `POST /v1/claims/{id}/pencom-decision` (`pencom_ref` + `decided_at`;
  **dual control: recorder ≠ the internal approver**, enforced both at
  record time and re-checked at payout). The route mirrors the death-claim
  pattern; recording requires the claim to be internally `APPROVED`.
  Approval opens the payout gate (the next `instruct-payment` posts);
  rejection moves the claim to `REJECTED` (terminal).
- `DEATH`-type benefit claims are exempt from this gate — they already
  carry the death engine's own `PENCOM_SUBMITTED`/`PENCOM_APPROVED` stage
  (above) before their payout is ever instructed.
- Non-en-bloc claims are untouched (delegated approvals regime). The
  PenCas submission route for general en-bloc claims is a follow-up — the
  recorded decision is the compliance gate today.

## Suggested routes (for the API layer — not wired here)

| Method | Route | Handler sketch |
|--------|-------|----------------|
| POST | `/v1/pencom/recapture` | parse body → `[]RecaptureRecord` → `PENCAPClient.SubmitRecapture` → `{batch_id}` |
| GET  | `/v1/pencom/recapture/{batchId}` | `PENCAPClient.FetchResults(batchId)` → `[]RecaptureResult` |
| POST | `/v1/pencom/transfers` | check `CanTransfer(lastTransferAt, now)` → `RTSHub.InitiateTransfer(pin, toPFA)` |
| GET  | `/v1/pencom/transfers` | `RTSHub.PollInbound(since)` → `[]TransferInstruction` |
| POST | `/v1/pencom/transfers/{id}/confirm` | `RTSHub.Confirm(id)`; on success drive local `Transition(StatusConfirmed)` |
| POST | `/v1/pencom/pssp/schedules` | `json.Marshal(payroll.Schedule)` → `PSSPClient.SubmitSchedule` → `{reference}` |
| GET  | `/v1/pencom/pssp/schedules/{ref}` | `PSSPClient.ScheduleStatus(ref)` → `ScheduleState` |

## Coupling to `internal/payroll`

`internal/payroll` does **not exist yet** in this tree (another agent is
building it). The PSSP connector therefore takes `scheduleJSON []byte` and
validates it is well-formed JSON — it never imports payroll, so there is no
compile-order dependency and no duplicated local types. When payroll lands,
the route handler just does `json.Marshal(schedule)`; money stays integer
kobo inside the payroll types (`money.Kobo`), never floats.

## Deviations from the mission spec

1. `ScheduleStatus` returns `(ScheduleState{Status, Reason}, error)` instead
   of `(status string, error)` so the REJECTED reason is not dropped.
2. `InitiateTransfer` returns `(TransferInstruction, error)` (signature was
   left open in the brief) to surface the rail-assigned ID and timestamp.
3. Added `ParseRecaptureFile` (not requested) because round-trip checksum
   verification / tamper detection tests need a reader, and the receiving
   side of a bilateral exchange will need it anyway.
4. State machine: brief said PENDING→VALIDATED→CONFIRMED|REJECTED|CANCELLED;
   additionally PENDING→CANCELLED is allowed (withdraw before validation).
   CONFIRMED/REJECTED/CANCELLED are terminal.

## Verification

```
go build ./internal/pencomrails/   # ok
go vet  ./internal/pencomrails/    # ok
go test ./internal/pencomrails/    # ok — 22/22 pass
```

Tests cover: field validation (12 negative cases), recapture round-trip,
checksum tamper + count tamper detection, response parsing, full state-machine
edge matrix, 364/365/400-day eligibility boundaries, CSV round-trip + bad
header/status, httptest happy paths for all four clients (asserting Bearer +
X-PFA-Code headers), 500→error for every method, malformed-JSON→error,
unknown-status→error, fail-closed env constructors, and the PenCas set:
envelope hash verification, receipt echo-mismatch rejection, missing
receipt_id rejection, non-ACCEPTED status rejection, per-op record layouts,
and nil-client fail-closed behaviour.

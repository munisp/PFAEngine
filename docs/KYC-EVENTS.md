# KYC-EVENTS — Platform-wide KYC/KYB event-trigger framework (Wave 30, Track B)

Business events anywhere on the platform automatically open the right
verification workflow. The framework is one engine
(`internal/kyctrig`) driving the EXISTING verification engines
(`internal/ekyc`, `internal/kyb`, `internal/casemgmt`, `internal/aml`)
behind a durable, idempotent trigger record — never a parallel pipeline.

```
member-svc createMember ──direct hook──► ┌─────────────────────────┐
member_device first-seen ─direct hook──► │ internal/kyctrig Engine │──► ekyc.Start (basic/refresh)
employer-portal POST /v1/employers ──►   │  rules table + dedup    │──► kyb.Submit → review queue
retiree.liveness.completed ──bus──────►  │  durable trigger records│──► casemgmt KYC_REVIEW / AML_ALERT
employment.changed ────────bus─────────► │  (snapshot write-through)│──► bus: verification.trigger.opened
daily sweeps (scheduler) ──job routes──► └─────────────────────────┘         ▲ notification-svc (Dapr sub)
```

## Rules table (`internal/kyctrig.Rules`)

| Event | Emit point (real) | Transport | Action | Outcome |
|---|---|---|---|---|
| `member.registered` | `cmd/member-svc` createMember | direct hook | `open_ekyc_session` level=`basic` | eKYC session iff none active; else trigger resolves immediately |
| `employer.registered` | `cmd/employer-portal` POST /v1/employers | direct hook (own engine, shared snapshot store) | `open_kyb_review` | `kyb.Submit` (registered identity only) ⇒ risk rules force MANUAL_REVIEW + KYC_REVIEW case |
| `member.device.changed` | `cmd/member-svc/device.go` registerDevice — NEW device via `DeviceRepo` first_seen semantics | direct hook | `flag_device_review` | `device_review` risk flag (+10) on the member's active eKYC session, else a deduped KYC_REVIEW case |
| `member.reactivated` | `internal/retiree` RecordLiveness with `prior_status` GRACE/SUSPENDED → ACTIVE | bus (`retiree.liveness.completed`) | `open_ekyc_session` level=`refresh` | re-verification session (RSA→person resolved via the registry) |
| `employment.changed` | `internal/member` Registry.AddEmployment | bus (`employment.changed`) | `flag_employment_change` | deduped KYC_REVIEW case (casemgmt duplicate-merge — no queue flood) |
| `document.expiring` | daily sweep (below) | job route | `open_ekyc_session` level=`refresh` | one trigger per (member, session, expiry date) |
| `kyb.rescreen.required` | daily sweep (below), per changed verdict | job route | `flag_kyb_rescreen` | business flagged REJECTED (fail-closed), AML_ALERT case, `aml.screening.flagged` |

Unknown event types are rejected (`kyctrig: no rule for event type`) — the
table is static code, like every other engine policy.

## Durability + idempotency

- Trigger records persist via the snapshot framework
  (`state_snapshot`, kind `kyctrig.trigger`; sweep watermarks under
  `kyctrig.sweep`) — `AttachSink`/`Restore`, same as ekyc/kyb.
- The trigger ID is a deterministic hash of the dedup key
  `tenant|event|action|subject|dedup` — an at-least-once bus redelivery,
  a retried registration, or a sweep re-run maps onto the SAME record:
  no duplicate session, review, or case. Proven by
  `internal/kyctrig` (replay + restore round-trips, incl. a live
  Postgres durability test) and `cmd/member-svc/kyctrig_live_test.go`.
- employer-portal runs its own trigger engine against the same
  `state_snapshot` store; its KYB engine uses the `kbp-` ID prefix so
  its sequence can never collide with member-svc's `kb-` sequence.
  The ops queue on member-svc sees cross-service triggers after a
  member-svc restart (restore-time merge) — see Honest limits.

## Scheduled sweeps

Registered in `cmd/scheduler` (5-field cron, local time), executed via
staff-gated job routes on member-svc; both write a durable watermark
(`kyctrig.sweep`) and a WORM `job_run`-style audit record:

| Job | Cron (default) | Route | Behaviour |
|---|---|---|---|
| `verification-doc-expiry` | `SCHED_VERIFICATION_DOC_EXPIRY` = `53 1 * * *` (01:53) | `POST /api/v1/jobs/verification-doc-expiry` | scans eKYC sessions for extracted `expiry_date` in the past ⇒ refresh trigger |
| `kyb-rescreen` | `SCHED_KYB_RESCREEN` = `47 5 * * *` (05:47) | `POST /api/v1/jobs/kyb-rescreen` | re-runs `aml.Screen` (Tier-3) over every director+UBO of every non-REJECTED business; new sanction verdict ⇒ flag + case + event; unchanged ⇒ strict no-op |

Both sweeps are exported run-functions
(`Engine.RunDocumentExpirySweep`, `Engine.RunKYBRescreenSweep`) — the
scheduler routes are thin wrappers, and the functions are exercised
directly in tests.

## API surface

- `GET /api/v1/members/{id}/verification/status` — member self-service
  (staff or OwnsRSA): eKYC session states, KYB business states for the
  member's current employers, pending triggers (`re_verification_due`),
  liveness-pairing summary (threshold + configured flag — fail-closed
  states are reported, never hidden).
- `GET /api/v1/ops/verification/triggers` — staff queue: paginated
  (`page`/`page_size` ≤ 200), filterable by `state` (OPEN/ACKED/RESOLVED)
  and `subject`.
- `POST /api/v1/ops/verification/triggers/{id}/ack` — staff ack
  (queue-triage marker, no dual control needed — it is not a
  verification decision), WORM-audited as `verification.trigger.acked`,
  idempotent re-ack.

Resolution is automatic where the platform already proves completion:
a `kyc.verified` decision (auto-approve or staff override) resolves the
member's open session triggers via the bus bridge
(`ResolveMemberVerification`).

## Notifications

Opened triggers publish `verification.trigger.opened` on the backbone
(envelopes carry IDs + privacy-safe capture facts only — hashed device
ids, never raw ids, never document material). notification-svc consumes
it through its existing Dapr subscription (`member-notification`
template keyed on the trigger ref), exactly the claim-style pattern.
KYB re-screen deltas additionally emit the pre-existing
`aml.screening.flagged` topic.

## Live proof (Wave 30, isolated PG15 :55443)

Two services booted against the live database
(`AUTH_DEV_MODE=true`, tenant `demo`):

1. `POST /api/v1/members` → member `prs-1` created; `GET
   /api/v1/members/prs-1/verification/status` showed eKYC session
   `ky-000001` auto-opened (`DOCUMENT_CAPTURE`, active) + OPEN trigger
   `kt-59cc…` (`member.registered`, level=basic).
2. `POST /api/v1/members/prs-1/autopay-plans` with `X-Device-ID:
   dev-live-A` twice (two plans): exactly ONE
   `member.device.changed` trigger; session `ky-000001` carries
   `risk_flags=["device_review"], risk_score=10`; trigger meta holds only
   `device_hash`/`device_count` — never the raw id.
3. `POST /api/v1/jobs/verification-doc-expiry` →
   `{scanned:1, opened:0}`; `POST /api/v1/jobs/kyb-rescreen` →
   `{scanned:0, opened:0}` (no lapsed documents / clean lists; the
   changed-verdict path is covered live in
   `internal/kyctrig.TestKYBRescreenSweep`).
4. `POST /v1/employers` on employer-portal → employer `emp-1`; shared
   snapshot store shows `kyb.business kbp-000001` status MANUAL_REVIEW,
   case `cs-000001`, trigger `kt-1937…`.
5. member-svc restart → `GET /api/v1/ops/verification/triggers` still
   returns all 3 triggers (restore from Postgres, incl. the
   employer-portal record — cross-service durability).
6. `POST /api/v1/ops/verification/triggers/kt-59cc…/ack` → ACKED by
   `ops-1`; notification-svc `/dapr/subscribe` advertises
   `verification.trigger.opened`, and a pushed CloudEvent delivered
   `dlv-1` (`status: sent`).
7. Bus-flow assertion (test consumer subscribed to the fanout):
   `cmd/member-svc.TestTriggerOnMemberRegistered`.

## Honest limits

- **Client capture integrity is unchanged.** Device ids are still
  opaque, client-generated, fail-open tokens (Wave 26/27 stance): a
  client can mint a fresh id per request and trigger device reviews at
  will — the cost is queue noise, never a money-path block. Triggers
  route subjects into REVIEW states via the existing fail-closed gates
  (eKYC manual review, KYB review, casemgmt SLAs); they never silently
  block or freeze money paths.
- **Cross-service visibility is restore-time.** employer-portal writes
  its trigger/KYB records to the shared snapshot store; member-svc's
  in-memory engines merge them on restart (the ops queue showed the
  employer trigger after restart). Real-time cross-service fanout is the
  Kafka/Dapr backbone, which the in-process dev bus does not bridge
  between processes.
- **Document expiry depends on extraction.** The sweep only sees
  documents whose expiry date the sidecar extracted into
  `Doc.Fields["expiry_date"]` (or flagged `Expired` at analysis).
  Ref-only submissions carry no date and are never swept — the
  registration-time risk flag (`no_document_image`) already routes those
  to manual review.
- **AML list freshness is operational.** The re-screen sweep re-runs
  `internal/aml.Screen` over whatever lists the process has loaded;
  list updates arrive via `LoadSanctions`/`LoadPEP` (deploy-time
  seeding) — the sweep detects deltas only when the loaded list changed.
- **Liveness challenge state stays in-memory** (docs/LIVENESS.md) — a
  restart invalidates in-flight pairing tickets by design; trigger
  records and sessions are durable, challenge nonces deliberately not.

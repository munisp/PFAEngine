# Union-Anchored Group Micropension (Wave 33 Track 2)

Engine `internal/coop` · persistence `internal/store.CoopRepo` · migration
`db/migrations/0045_coop_unions.sql` · routes `cmd/member-svc/routes_unions.go`
· staff UI `apps/staff-portal/src/views/UnionAdmin.tsx`.

## Market rationale

Nigeria's informal sector — market traders, okada/keke riders, artisans and
trade-association members — earns daily cash, has no employer payroll to
carry a pension deduction, and is exactly the population PenCom's Micro
Pension Plan (now the Personal Pension Plan) was created to reach. The
binding constraint is **distribution and trust**, not willingness: an
individual informal worker will not walk into a PFA branch, but they
already pay daily/weekly dues to their market union or cooperative and
trust its leadership.

Union anchoring turns the cooperative into the distribution channel:

- The PFA contracts with the **union**, not one member at a time. The
  union admin (e.g. the Iya Oloja of a market) is the onboarding agent.
- Contributions are **weekly micro-debits timed to market days** — small
  enough (₦200–₦50,000 per week) to come out of daily takings, frequent
  enough to build the savings habit.
- Collection performance is managed **per union** (collection rate,
  paused members), so the PFA's field officers manage a few hundred
  unions, not millions of individuals.

## Data model (0045_coop_unions.sql)

| Table | Nature | Notes |
|---|---|---|
| `coop_union` | mutable reference data | `status` ACTIVE/SUSPENDED; suspension halts future debits, never deletes history |
| `coop_member` | mutable operational state | one row per (tenant, union, member_ref); `weekly_amount_kobo` CHECK 20,000–5,000,000 (₦200–₦50,000); status ACTIVE/PAUSED/EXITED, EXITED terminal |
| `coop_debit_run` | **WORM money truth** | one row per (tenant, union, member, week) — POSTED / FAILED / SKIPPED with reason and the deterministic ledger ref; UPDATE and DELETE blocked by trigger (`reject_innovation_mutation`, 0013) |

The ledger journal remains the ultimate money truth; `coop_debit_run` is
the union-scoped audit projection of every attempt. A wrong run is
corrected by a compensating ledger entry, never by rewriting the row.

## Debit cadence and idempotency

`Engine.GenerateWeeklyDebits(ctx, tenant, unionID, weekStart)` generates
one debit per rostered member per market week:

- **ACTIVE** member → posts Dr `custody-cash` / Cr `member-rsa:{ref}`
  through the `ledgerswitch.Backend` money path (the same backend switch
  every member-svc flow uses, so the TigerBeetle migration is
  transparent).
- **PAUSED / EXITED** member → SKIPPED record with the reason (the audit
  trail shows the member was considered, not silently absent).
- Ledger rejection → FAILED record with the reason. A failure is data,
  not silence.

Idempotency is layered:

1. deterministic ledger reference
   `coop:debit:{unionID}:{memberRef}:{weekStart}` — a re-run resolves to
   the same key;
2. the engine's run register (per-tenant, keyed by that ref);
3. a **ref-scan of the ledger journal** covering the crash window between
   `Post` and record (the same `ledgerReferences` convention as the
   contribution upload path);
4. the `UNIQUE (tenant_id, union_id, member_ref, week_start)` constraint
   and `UNIQUE (tenant_id, ledger_ref)` index on `coop_debit_run`.

A re-run of the same week therefore posts nothing twice and returns the
already-recorded outcomes.

## Bulk onboarding and the consent seam

`OnboardMembers` takes `[]Prospect{member_ref, weekly_amount_kobo}` and
returns per-row results: ONBOARDED / DUPLICATE (idempotent skip — a
roster re-upload is a no-op) / REJECTED (with reason). The batch never
fails wholesale on a bad row.

Member existence/consent goes through the injected `MemberVerifier`
interface. `cmd/member-svc` wires the default implementation against the
member registry: the ref must resolve to an RSA in the same tenant with
an ISSUED PIN and ACTIVE status (PIN issuance implies the KYC-passed,
consented onboarding completed). The seam is deliberately an interface so
a stricter consent-record check (NDPA consent registry) can replace it
without touching the engine.

## API surface (member-svc)

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/api/v1/unions` | staff | register a union |
| GET | `/api/v1/unions` | staff | union register + per-union aggregates |
| GET | `/api/v1/unions/{id}` | staff | one union + roster |
| POST | `/api/v1/unions/{id}/members:bulk` | staff | bulk roster onboarding |
| POST | `/api/v1/unions/{id}/debits:run` | staff | trigger a market-week run `{week_start}` |
| GET | `/api/v1/unions/{id}/dashboard` | staff | roster mix, expected vs collected, collection rate, recent WORM runs |
| GET | `/api/v1/unions/mine` | member | the caller's own memberships (claims-scoped, fail closed) |

Staff identity comes from the verified claims (`actorOf`); every mutation
mirrors into the WORM audit chain.

## Durability

House write-through pattern (as `internal/accrued`, `internal/agents`):
the engine keeps in-memory maps and writes through to `CoopRepo` on every
mutation (best-effort, `persist.OnError`); `Restore` rehydrates per
tenant with DB-wins-per-record semantics; a nil repo is in-memory mode.
`wireCoop(db)` in `routes_unions.go` builds engine + repo.

## Honest caveats

- **The debit is a ledger sweep, not a cash collection.** The posting Dr
  custody-cash / Cr member-rsa records the contribution once the union's
  collected cash has reached custody. Physical cash collection from
  market stalls, POS/agent cash-in and the float reconciliation that
  proves the cash arrived are OUT OF SCOPE for this module — they are the
  agent-network/recon surfaces. A POSTED run means money moved in the
  ledger; it does not by itself prove the member's cash was collected.
- **Collection rate is attempted-based**: collected / (POSTED + FAILED)
  over recorded runs; SKIPPED (paused/exited) members are excluded, so
  the rate measures ledger success, not member-level payment discipline.
- **Consent is a proxy.** The default verifier treats an ACTIVE RSA with
  an ISSUED PIN as consented. A purpose-specific consent artifact (NDPA)
  per union membership is a documented follow-up.
- **EXITED is terminal** for a membership row by design; a genuine re-join
  requires a deliberate operational decision, keeping the audit trail
  unambiguous.
- Debit runs are triggered by staff (or, once wired, a scheduler job);
  there is no built-in market-day calendar per union yet — `week_start`
  is caller-supplied.

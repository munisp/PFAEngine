# PROOF OF PENSION — member-verifiable contribution receipts

_Wave 33 (RADICAL-TRANSPARENCY). Engine: `internal/proof` · store:
`internal/store/proof_repo.go` · schema: `db/migrations/0046_proof_receipts.sql`
· Rust mirror: `ledger-core/src/receipt.rs` · member UI:
`apps/member-pwa/src/views/VerifyReceipt.tsx` · API:
`cmd/member-svc/routes_proof.go`._

## Why this exists (the Nigerian trust problem)

Every Nigerian pension member knows the fear: the contribution left the
payslip, but did it reach the RSA? PenCom's CPS was built to answer that
with process — custodians, PFAs, audits — but process asks the member to
*trust* an institution they cannot check. Stories of "missing"
remittances (usually reconciliation breaks, occasionally worse) are why
members call their PFA every month.

PROOF OF PENSION replaces "trust us" with "check it yourself":

1. **Every posted ledger entry mints one receipt.** The moment a
   contribution (or any money movement) commits to the double-entry
   journal — the same journal the Wave 32 transactional outbox guarantees
   is never silently lost — a receipt is minted.
2. **Receipts are hash-chained per tenant** (transparency-log style).
   Each receipt commits to the previous receipt's hash, so deleting or
   inserting a receipt breaks every later link. The chain is the
   money-truth trail.
3. **The recipe is public** (below). A member, a union, PenCom or an
   auditor can recompute any receipt hash from the receipt fields alone —
   no API key, no permission, no trust in PFAEngine required. A
   dependency-free Rust mirror (`ledger-core/src/receipt.rs`) produces
   byte-identical hashes, pinned by cross-language test vectors.
4. **Receipts are WORM.** The `proof_receipt` table's trigger rejects
   UPDATE and DELETE (`reject_innovation_mutation()`, the house
   append-only blocker). Not even a DBA can quietly rewrite the past.

## The hash recipe (recompute it yourself)

A receipt commits to exactly this pipe-joined string:

```
pfaengine/proof-receipt/v1|{tenant_id}|{entry_id}|{reference}|{amount_kobo}|{posted_at}|{prev_hash}
```

- `tenant_id` — the PFA tenant (e.g. `demo-pfa`).
- `entry_id` — the journal entry id (e.g. `le-123`); globally unique.
- `reference` — the journal reference exactly as posted (e.g.
  `contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000`).
- `amount_kobo` — the entry's **total debits** in kobo (integer; by
  double-entry this equals total credits). ₦7,700.00 is `770000`.
- `posted_at` — RFC3339Nano in UTC, exactly as stored
  (e.g. `2026-03-10T12:00:01.123456789Z`).
- `prev_hash` — the previous receipt's hash **for the same tenant**; the
  first receipt uses 64 ASCII zeros
  (`0000000000000000000000000000000000000000000000000000000000000000`).

`receipt_hash = lowercase_hex( SHA-256( canonical_string ) )`.

Worked example (cross-language test vector 1, verified identically by the
Go and Rust implementations):

```
canonical = pfaengine/proof-receipt/v1|demo-pfa|le-1|contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000|770000|2026-03-10T12:00:00Z|0000000000000000000000000000000000000000000000000000000000000000
sha256    = 4938e51681a6f5f76fb8ca6b358d8c5a59064ac4f8e0427615ed7e8beb4a5bf7
```

One line of shell proves a receipt:

```sh
printf '%s' "pfaengine/proof-receipt/v1|demo-pfa|le-1|contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000|770000|2026-03-10T12:00:00Z|0000000000000000000000000000000000000000000000000000000000000000" | sha256sum
```

## Chain semantics

- **Per-tenant chains.** Each tenant's receipts form an independent chain
  with its own genesis. `tenant_id` is inside the canonical string, so a
  receipt can never be transplanted across tenants.
- **Position matters.** Receipt N's `prev_hash` is receipt N−1's
  `receipt_hash`. `VerifyChain` walks from genesis recomputing every
  link; a deleted receipt leaves the next link's `prev_hash` dangling and
  an edited receipt no longer recomputes — both are reported with the
  exact position and entry id of the break.
- **Issuance is idempotent.** `entry_id` is the end-to-end idempotency
  key (UNIQUE, `ON CONFLICT DO NOTHING`). The live event consumer, the
  at-least-once outbox relay redelivery, and the staff backfill
  (`POST /api/v1/proof/receipts:backfill`) all converge: one receipt per
  journal entry, never two.
- **Reversals are receipts too.** A `REV:` correction entry gets its own
  receipt chained after the original — corrections are visible, never
  silent edits.

## API

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/api/v1/proof/receipts?member_id=` | member (own RSA) or staff | the member's receipts, in chain order, plus the chain summary |
| POST | `/api/v1/proof/verify` | member (own entries) or staff | `{entry_id, receipt_hash}` → `VALID`/`INVALID` + position, recomputed from genesis |
| GET | `/api/v1/proof/allocation?month=YYYY-MM&member_id=` | member (own RSA) or staff | plain-language monthly allocation breakdown |
| GET | `/api/v1/solvency/{fundID}` | any authenticated caller | public solvency snapshot (no member PII) |
| GET | `/api/v1/proof/chain/verify` | staff | whole-chain audit (ops) |
| POST | `/api/v1/proof/receipts:backfill` | staff | mint missing receipts from the journal, idempotently |

The solvency snapshot is intentionally anonymous: tenant-level aggregates
(AUM, month-to-date contributions/payouts) plus the chain length, head
hash and validity. It can be made fully public by adding the path to the
`memberPublicPath` allowlist in `cmd/member-svc/main.go`.

## Monthly allocation breakdown — honest labels

`GET /api/v1/proof/allocation` renders the member's month from the
journal postings that touch their RSA account (`member-rsa:{id}`):
contributions in, money out, classified by the house reference
conventions (`contrib:`, `REV:`, `recon-suspense:`, `penalty:`, `ispo:`,
`fcy:`). Every line is labelled:

- **recorded** — a journal posting exactly as committed; it is
  bookkeeping fact and has a receipt;
- **derived** — arithmetic over recorded lines (totals, net). Derived
  numbers are convenience, not postings.

Anything the journal cannot classify is shown as an unclassified ledger
movement, never silently dropped or dressed up.

## Solvency snapshot — what it is and is not

`FundSolvency` reports: `aum_kobo` (total member RSA liability on the
cash journal), `contributions_mtd`, `payouts_mtd`, `receipt_count`,
`chain_head_hash`, `chain_valid`.

Caveat: the cash journal does not split custody balances by fund —
unitization (units × NAV per fund) lives in the funds registry. The
`fundID` scopes the dashboard label; the cash AUM is tenant-wide. A
per-fund cash split requires fund-level custody accounts and is a
deliberate future change, not a silent approximation.

## Honest caveats (read this before trusting the dashboard)

1. **The chain proves the receipt SET, not investment performance.** It
   proves that every journal entry minted a receipt and that no receipt
   was silently deleted, inserted or edited *since minting*. It does not
   prove the fund's NAV is fair, that investments returned anything, or
   that a contribution was invested well — those are the funds registry,
   NAV publication and custodian attestation stories.
2. **Garbage in, proven garbage.** The chain commits to what the journal
   recorded. If a wrong amount were posted, the receipt would faithfully
   prove the wrong amount (corrections are `REV:` entries — also
   receipted, also visible).
3. **The head hash is the anchor.** Anyone can pin `chain_head_hash`
   (e.g. a daily newspaper-style publication or a regulator mirror) and
   later detect any rewrite of history before that point. Without an
   externally pinned head, a full chain rebuild is theoretically possible
   by an attacker with total database control — publish the head.
4. **Receipts contain no balances.** A receipt proves a posting happened;
   it is not a statement of what you own. The monthly statement (FR-501)
   remains the balance document.

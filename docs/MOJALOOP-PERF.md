# MOJALOOP-PERF — DFSP connector hot-path optimization (Wave 31, Track B)

Allocation/latency profile of `internal/mojaloop` before and after the
Wave 31 pass. All numbers from `go test ./internal/mojaloop -run xxx
-bench . -benchmem` on the shared sandbox (AMD EPYC, 2 vCPU, Go 1.23.4,
`-count 1..2`, `benchtime 200x..1s`). Micro numbers are indicative, not
SLAs; the **scaling** fixes are the substantive ones (§1, §4).

## Headline results

| Benchmark | Before | After | Delta |
|---|---|---|---|
| `BenchmarkReceiveTransfer` | 10,355 ns · 15,417 B · 27 allocs @200 iters, **degrading to 225,688 ns · 646 KB @10k iters** | **4,473 ns · 2,417 B · 27 allocs, flat** (354k–400k iters) | ~50× at scale; O(journal)→O(1) |
| `BenchmarkReceiveBulkTransfer` (16 items) | 1,121,492 ns · 3.38 MB · 626 allocs @200 iters, degrading to **12.4 ms · 28.8 MB @1.7k iters** | **62,292 ns · 48.6 KB · 526 allocs, flat** | ~18–200× |
| `BenchmarkNewTransferID` | 763 ns · 187 B · 7 allocs | **476 ns · 64 B · 2 allocs** | 1.6× |
| `BenchmarkJWSVerify` (EdDSA, hub mode) | 44,538 ns · 1,101 B · 6 allocs | **41,207 ns · 352 B · 1 alloc** | allocs ÷6 (time is Ed25519-bound) |
| `BenchmarkHashFulfilVerify` | 150 ns · 48 B · 2 allocs | **111 ns · 0 B · 0 allocs** | zero-alloc |
| `BenchmarkBulkFingerprint` (64 items) | 16,464 ns · 4,948 B · 324 allocs | **3,966 ns · 128 B · 2 allocs** | 4.2×, allocs ÷162 |
| `BenchmarkTxnFingerprint` | 403 ns · 363 B · 9 allocs | **182 ns · 128 B · 2 allocs** | 2.2× |
| `BenchmarkPostTransfer` (httptest sink) | 38,692 ns · 8,729 B · 102 allocs | 40,788 ns · 7,937 B · 99 allocs | ~wash (dominated by net/http) |
| `BenchmarkPostBulkTransfer` (16 items) | 53,876 ns · 15,825 B · 163 allocs | **47,875 ns · 10,258 B · 130 allocs** | −35% bytes, −20% allocs |

## 1. Posted-ref replay guard: O(journal) → O(1) per request

`Engine.posted()` — the money-side idempotency guard that runs on every
receive, settle and reversal — scanned the entire ledger journal
(`Entries()` copies it) on every call. With N transfers posted, the
receive path was O(N) per request, i.e. O(N²) cumulative: the
benchmark showed 646 KB/op and 226 µs/op by 10k journal entries.

Fix (`mojaloop.go`): a `postedRefs` index seeded once at construction
from the journal (refs prefixed `mojaloop:` — every production writer
of such refs is this package, verified repo-wide), kept current by
`markPosted` after every successful `Post`. The journal is WORM, so a
seeded index is exact for both positive and negative lookups. Fail-
closed posture preserved: an engine constructed without the seed pass
(flag unreachable via `New`) degrades to the original full scan
(`TestPostedRefScanSafetyNet`), and a journal restored **before**
engine construction — the member-svc boot order — is indexed
(`TestPostedRefIndexSeededFromJournal`).

## 2. Content fingerprints: fmt.Fprintf → pooled append

`bulkFingerprint`/`txnFingerprint` hashed per field with `fmt.Fprintf`
(~5 allocs per item). Replaced with append into a `sync.Pool` scratch
buffer + `strconv.AppendInt` + one `sha256.Sum256`. **Byte layout is
unchanged** (`%s|%s|%s|%d|%s;`), pinned by
`TestFingerprintLayoutPinned`, so stored `ContentHash` replay contracts
survive the upgrade.

## 3. JWS / fulfil verify: zero-alloc hot paths

`edJWSVerifier.Verify` (hub mode, every hub-facing request):
`strings.Split` → `strings.Cut`, header and 64-byte signature decode
into stack buffers, payload match re-encodes the body into a pooled
scratch and compares on the encoded side (base64url is canonical).
`HashFulfilVerifier` decodes into stack buffers with a 128-char input
cap (ILP preimages are 32 bytes / 43 chars). Both verifiers are now
heap-free on the success path; Ed25519 verification time dominates and
is unchanged.

`newTransferID` (every quote/payout/bulk item): hand-rolled hex into a
36-byte stack array instead of `fmt.Sprintf` (7→2 allocs).

## 4. Hub client: typed bodies + pooled encode buffers

`PostBulkTransfer` built `map[string]any` + `[]any` (interface boxing
per item); now a typed `bulkBody` with a contiguous `[]transferBody`.
Both POST paths marshal through a pooled `bytes.Buffer` via
`json.Encoder` instead of `json.Marshal`'s result copy. Modest but real
(−35% bytes on the bulk path); the remainder is net/http machinery.

## What was deliberately NOT changed

- **Single `Engine.mu` mutex** shared by the transfer maps and the
  bus/audit hooks. Splitting it is possible but touches every critical
  section for a contention profile we did not measure as hot (lock
  hold times are map-ops only). Residual if profiling ever shows
  contention.
- **`posted()` journal scan inside `internal/ledger`** — the WORM
  journal still has no reference index; other subsystems (contribution
  engine, ISPO) keep their own ref-scan guards. A ledger-level
  `PostedRefs` index would help them too but is outside this track's
  file scope.
- HTTP route-layer JSON decode (`cmd/member-svc/routes_mojaloop*.go`) —
  outside this track's scope; no route changes made.

## Invariants preserved (all existing tests pass, plus new ones)

FSPIOP semantics, the idempotent state machine, WORM terminal rows,
fail-closed hub mode, simulator-mode permissiveness, and the
replay/conflict contract — covered by `go test ./internal/mojaloop
./cmd/member-svc ./cmd/mojaloop-sim` (also under `-race`). New tests:
`wave31_test.go` (seeded-index restart semantics, scan safety net,
layout pin, replay no-double-post) and `bench_test.go` (the
benchmarks above).

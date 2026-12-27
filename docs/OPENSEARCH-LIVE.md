# OpenSearch — Live Verification

Date: 2026-12-27. This documents the first live run of OpenSearch against
PFAEngine code: what exists, what was verified end-to-end, live-found bugs
and their fixes, and honest gaps.

## TL;DR

- **Before this exercise no Go or Python code referenced OpenSearch at
  all** — the tuning pack (Wave 17) and the compose service existed, but
  nothing wrote to or queried the node. That was the honest finding.
- Minimal wiring now exists in the **audit service** (the workload the
  tuning file sizes for: "log/audit search"): `internal/audit/opensearch.go`
  is a fail-soft write-through `Indexer` (same convention as the Wave-6
  `Repo` write-through), and `GET /v1/audit/search` prefers OpenSearch when
  `OPENSEARCH_URL` is set, falling back to the in-memory projection scan
  otherwise. Verified live end-to-end.

## Environment

| Item | Value |
|---|---|
| OpenSearch | 2.19.1 (`linux-x64` tar, artifacts.opensearch.org; Lucene 9.12.1) |
| JDK | Sandbox has OpenJDK 17.0.20. OpenSearch 2.19.1 **defaults to its bundled Adoptium JDK 21.0.6** and also boots green on the sandbox JDK 17 (`OPENSEARCH_JAVA_HOME=/usr/lib/jvm/java-17-openjdk-amd64`) — both verified live; data dir shared across the switch. |
| Layout | single node, `discovery.type: single-node`, loopback only |
| Security | `plugins.security.disabled: true` (dev route per tuning file; matches compose `DISABLE_SECURITY_PLUGIN=true`) |
| Heap | `-Xms1g -Xmx1g` via `OPENSEARCH_JAVA_OPTS` (compose dev profile uses 512m; the 16g in `opensearch-jvm.options` is the documented 32 GB-node example, not applicable here) |

## Tuning-file keys: live parse check

`deploy/tuning/opensearch.yml` carries three active keys; all three were
applied verbatim to `config/opensearch.yml` and the node booted and
reached green with them:

```
discovery.type: single-node          # booted green, 1 node, no quorum
indices.memory.index_buffer_size: 10%  # confirmed in _cluster/settings defaults
indices.queries.cache.size: 10%        # confirmed in _cluster/settings defaults
```

Everything else in the file is comments/templates. The file's own claim
that `index.refresh_interval` cannot be set cluster-wide was honoured: it
is applied per-index by `EnsureIndex` (see mapping below) and confirmed in
`_settings`. **No tuning key broke boot — zero config bugs found.**

## Index contract (code-owned, auto-created)

`EnsureIndex` (HEAD → PUT on 404) creates `audit-events` — the name
matches the tuning file's `audit-*` template guidance:

```json
{
  "settings": {"index.refresh_interval": "30s", "number_of_shards": 1, "number_of_replicas": 0},
  "mappings": {"properties": {
    "seq": "long", "tenant_id": "keyword",
    "actor":  "text(analyzer=simple) + .keyword",
    "action": "text(analyzer=simple) + .keyword",
    "entity_type": "keyword", "entity_id": "keyword",
    "before": {"type": "object", "enabled": false},
    "after":  {"type": "object", "enabled": false},
    "search_text": "text(analyzer=simple)",
    "consent_ref": "keyword", "kyc_ref": "keyword",
    "at": "date", "prev_hash": "keyword", "hash": "keyword" }}
}
```

The document body is the WORM `audit.Event` plus a denormalized
`search_text` field (recursive leaf-flatten of before/after; kobo
literals preserved via `json.Number`). Doc ID `{tenant_id}-{seq}` makes
re-indexing idempotent.

## Live-found bugs (fixed in this change)

1. **No OpenSearch client existed anywhere** → added
   `internal/audit/opensearch.go` + wiring in `cmd/audit/main.go` +
   `GET /v1/audit/search`.
2. **`action` as pure keyword made search useless**: `multi_match` over a
   keyword field is exact-term-only, so `q=reassign` returned **0 hits**
   against `case.reassign` (caught in the first live transcript).
3. **Standard analyzer keeps dotted tokens whole**: even as text,
   `case.reassign` tokenizes as ONE `<ALPHANUM>` token (hostname rule) —
   verified via `_analyze`. Fixed with `analyzer: simple` on
   actor/action/search_text (splits on non-letters).
4. **`flat_object` text search is broken on 2.19.1** for this use: single
   token `match` on `after.note` returned 0 hits; `_analyze` on the
   subfield 500s with `NullPointerException` ("analyzer is null"). Only
   full-string `match`, `wildcard` and `term` queries worked. Replaced
   with stored-but-not-indexed objects + denormalized `search_text`.
5. **`audit.OnError` was only wired when `DATABASE_URL` was set**, so
   in-memory dev mode would have silently dropped index write failures.
   `cmd/audit/main.go` now wires the logger unconditionally.

## Transcript (live, this sandbox)

```
# write path (real service route, tenant header)
POST :8090/v1/audit/events  X-Tenant-ID: tenant-a
  {"actor":"ops-agent-1","action":"case.reassign","entity_type":"case",
   "entity_id":"C-101","after":{"assignee":"agent-1","note":"sla breach escalation"}}
→ 201 {"seq":1,...,"hash":"88259ec1..."}      # chain + index write-through

# query path
GET :8090/v1/audit/search?q=reassign   → {"engine":"opensearch","count":3, [C-101,C-102,C-103]}
GET :8090/v1/audit/search?q=sla        → {"engine":"opensearch","count":3}   # payload leaf search
GET :8090/v1/audit/search?q=M-77       → {"engine":"opensearch","count":1}   # keyword entity_id
GET :8090/v1/audit/search?q=case (tenant-b) → {"engine":"opensearch","count":1,[C-999]}  # tenant isolation
POST :8090/v1/audit/verify → {"verified":true,"events":5}

# fail-soft, verified live with OpenSearch KILLED:
GET .../search?q=reassign → {"engine":"projection","count":3}   # logged fallback
POST .../events           → 201 seq=6                            # hot path unaffected
# recovery: engine returns to opensearch; the seq=6 doc written during the
# outage is NOT in the index until repaired (see Gaps — the Wave 26
# reindex route, POST /v1/audit/reindex, closes exactly this hole). Chain
# verify after a 2000-event load: {"verified":true,"events":2000}.
```

## Throughput sample (this sandbox, 1 GB heap, single node)

| Path | Result |
|---|---|
| Service write path (`POST /v1/audit/events`, 20 concurrent, 2000 events: hash chain + projection + synchronous index write-through) | **399 docs/s**, 2000/2000 ok, chain verified |
| Direct `_bulk` API, batch=100 | **14,403 docs/s** (2000 docs) |
| Direct `_bulk` API, batch=1000 | **37,491 docs/s** (2000 docs) |

The gap is expected: the hot path does one synchronous HTTP `_doc` PUT per
event. A bulk/flush indexer (or the index template's 30s refresh absorbing
bursts) is the documented scaling lever if audit ingest ever outgrows the
direct path; the durable chain stays authoritative regardless.

## Gaps (honest)

- **Single node, security disabled** — dev profile only. Prod needs the
  security plugin + TLS and must not expose 9200 to the app network
  (tuning file says this; not done here).
- ~~**No reindex/replay**~~ **CLOSED (Wave 26)**: `POST /v1/audit/reindex`
  (staff-only, verified claims) walks the authoritative WORM chain — the
  durable `audit_event` table via the attached Repo — in batches of 200,
  checks document presence (`_mget`, idempotent ids = `tenant-seq`), and
  re-bulk-indexes only the missing documents. It reports
  `{tenants, scanned, indexed, already_present}`; a re-run on a complete
  index indexes nothing. When `OPENSEARCH_URL` is unset the route answers
  503 (fail-soft — the durable chain stays authoritative). Mounted on the
  api-gateway via the existing `/api/v1/audit` subtree (no new gateway
  route needed). Previously, events written during an outage stayed out
  of the index (verified live: `tenant-a-6` absent after recovery); that
  is now exactly the repair this route performs. Covered by
  `internal/audit/reindex_test.go` (full/partial/idempotent re-run/error
  surfaces against a fake OpenSearch node) and
  `cmd/audit/reindex_test.go` (staff gate, 503 fail-soft, auth chain).
- **No ISM/rollover**: one `audit-events` index; the tuning file's
  ISM/force-merge guidance for daily `audit-*` indices is not implemented.
- ~~**Write-through is synchronous**~~ **SUPERSEDED (Wave 31)**: the
  write-through is now batched (`BulkAccumulator`, see the Wave-31
  section below) — appends buffer in-process and flush via `_bulk` on
  size/time/shutdown triggers. The 5s client timeout still bounds each
  flush; failures degrade via `OnError`, never fail the append.
- **`top_queries-*` system index** (query-insights plugin) booted with 1
  replica on a single node → yellow until `number_of_replicas: 0` was set
  live. Not our tuning, but it is the only yellow-health surprise.
- Search is `multi_match` over five fields; no date filters/pagination
  beyond `limit` yet.

---

## Wave 31 — batched write-through (`_bulk` accumulator), HERMETIC

**Live status: hermetic this wave.** The OpenSearch 2.19.1 binary was
not persisted in the sandbox (`/tmp` wipe); re-download was checked and
skipped — the 2.19.1 linux-x64 tarball is 964 MB, not "fast" by the
track's bar. Everything below is verified against an `httptest` fake
`_bulk` server (`internal/audit/bulk_test.go`). The wire format (`_bulk` NDJSON,
action+doc pairs, per-item error decoding) is UNCHANGED from the Wave-26
`BulkIndex` that was verified live in the reindex run — the accumulator
only changes WHEN bulk calls happen, not their shape.

### What changed

Before Wave 31 the write-through issued one HTTP `PUT
/{index}/_doc/{id}` per audit event (synchronous on the Append hot
path). `cmd/audit` now wraps the `OSIndexer` in a `BulkAccumulator`
(`internal/audit/bulk.go`) that batches into `POST /_bulk` flushes:

| Trigger | Default | Env |
|---|---|---|
| size: flush when N docs buffered | 200 | `AUDIT_BULK_MAX_DOCS` |
| time: flush interval while anything is pending | 2s | `AUDIT_BULK_FLUSH_INTERVAL` |
| shutdown: `Close` drains the buffer after the HTTP server stops | bounded 10s | — |

The reindex repair path now shares the same sizing: `Reindex(..., 0)`
resolves `AUDIT_BULK_MAX_DOCS` (fallback `ReindexBatchSize` = 200), and
`cmd/audit/reindex.go` passes 0 so hot path and repair path always agree
on bulk size.

### Durability / fail-soft (unchanged guarantees, honestly restated)

- The **WORM chain stays the source of truth**. Batching adds at most
  `AUDIT_BULK_FLUSH_INTERVAL` (default 2s) of extra index lag: events
  sitting in the buffer when the process crashes are durable in the
  chain and are re-picked by `POST /v1/audit/reindex` (idempotent by
  document id `tenant-seq`). Crash window = buffered, unflushed docs.
- Flush failures are fail-soft exactly like the old per-event path:
  errors go to `OnError` (logged by `cmd/audit`), never fail the
  Append. A failed flush re-queues its docs once for the next trigger
  (capped; the chain + reindex bound the worst case regardless).
- During the shutdown drain, post-`Close` `Index` calls degrade to the
  direct per-event path so nothing is silently dropped.

### Expected effect

OpenSearch charges near-constant overhead per HTTP request; batching
200 docs per `_bulk` removes ~99% of write-path round-trips on a busy
audit chain (measured shape verified hermetically: 3 appended events →
exactly 1 `_bulk` call; `Stats()` exposes docs/round-trips for live
confirmation). The Wave-26 live throughput sample (single node, 1 GB
heap) was dominated by per-request cost, so the live write-throughput
ceiling should rise roughly proportionally — **not re-measured live
this wave; treat as expected, not measured.**

### Tests

`internal/audit/bulk_test.go` (all hermetic against `httptest`):
size trigger (one `_bulk` for N=maxDocs), timer trigger, failure
re-queue + recovery, `Close` drains then degrades to direct, Store-level
fail-soft while the fake is down, shared reindex sizing via
`AUDIT_BULK_MAX_DOCS`, malformed-env fail-closed parsing. All Wave-26
reindex/search tests stay green.

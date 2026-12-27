package audit

// bulk.go — Wave 31: batched OpenSearch write-through.
//
// The Wave-26 write-through indexes one HTTP PUT per audit event, so
// every Append costs a full round-trip (and OpenSearch pays per-request
// overhead for a 1-doc index op). BulkAccumulator is an Indexer
// decorator over *OSIndexer that accumulates events in-process and
// flushes them as one _bulk request on size or time triggers
// (defaults: 200 docs or 2s, env-tunable).
//
// Durability contract (unchanged): the WORM chain (Postgres audit_event
// via the attached Repo, else the in-memory projection) remains the
// source of truth. The accumulator adds AT MOST flush-interval seconds
// of extra index lag on a crash — events pending in the buffer are
// durable in the chain and are re-picked by the reindex repair path
// (POST /v1/audit/reindex, idempotent by event document id). Indexing
// stays fail-soft exactly like the per-event write-through: flush
// failures go to OnError and never fail the audit Append hot path; a
// failed flush RE-QUEUES its docs once (they are durable in the chain,
// and reindex is the ultimate repair — the re-queue is only a courtesy
// retry for transient blips).
//
// Flush triggers:
//   - size: len(pending) >= AUDIT_BULK_MAX_DOCS (default 200) flushes
//     synchronously on the appending goroutine (backpressure bound).
//   - time: a timer flushes every AUDIT_BULK_FLUSH_INTERVAL (default 2s)
//     while any doc is pending.
//   - shutdown: Close flushes whatever remains (bounded by the caller's
//     context; cmd/audit gives it the post-shutdown drain window).

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"time"
)

// Defaults for the bulk write-through (env-tunable; malformed values
// fail closed to these with a logged warning). The max-docs default is
// the canonical ReindexBatchSize (200) via DefaultBulkMaxDocs so the
// hot path and the reindex repair path share one sizing.
const defaultBulkFlushInterval = 2 * time.Second

// envInt parses a positive int env var, failing closed to def.
func envInt(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	log.Printf("[audit] %s=%q invalid (want positive int); using default %d", name, raw, def)
	return def
}

// envDuration parses a positive duration env var ("2s" or bare
// milliseconds "2000"), failing closed to def.
func envDuration(name string, def time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	log.Printf("[audit] %s=%q invalid (want duration e.g. 2s); using default %s", name, raw, def)
	return def
}

// DefaultBulkMaxDocs is the shared bulk sizing for the hot-path
// accumulator and the reindex repair path (AUDIT_BULK_MAX_DOCS,
// default ReindexBatchSize).
func DefaultBulkMaxDocs() int { return envInt("AUDIT_BULK_MAX_DOCS", ReindexBatchSize) }

// BulkAccumulator batches the search write-through into _bulk flushes.
// Safe for concurrent use; Append holds the store lock per event, but
// the reindex path and Close may race appends.
type BulkAccumulator struct {
	inner       *OSIndexer
	maxDocs     int
	flushEvery  time.Duration
	mu          sync.Mutex
	pending     []Event
	timer       *time.Timer
	closed      bool
	flushedDocs int64 // cumulative docs successfully bulk-indexed
	flushCalls  int64 // cumulative _bulk round-trips
}

// NewBulkAccumulatorFromEnv wraps inner with the env-tuned batching
// defaults (AUDIT_BULK_MAX_DOCS, AUDIT_BULK_FLUSH_INTERVAL).
func NewBulkAccumulatorFromEnv(inner *OSIndexer) *BulkAccumulator {
	return &BulkAccumulator{
		inner:      inner,
		maxDocs:    DefaultBulkMaxDocs(),
		flushEvery: envDuration("AUDIT_BULK_FLUSH_INTERVAL", defaultBulkFlushInterval),
	}
}

// Index buffers e for the next flush. The size trigger flushes inline;
// errors are returned (the Store's write-through reports them via
// OnError and never fails the Append — same fail-soft contract as the
// per-event path).
func (b *BulkAccumulator) Index(ctx context.Context, e Event) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		// Post-shutdown events must not be dropped silently: index
		// directly so the write-through keeps working during drain.
		return b.inner.Index(ctx, e)
	}
	b.pending = append(b.pending, e)
	full := len(b.pending) >= b.maxDocs
	if !full && b.timer == nil {
		b.timer = time.AfterFunc(b.flushEvery, func() {
			if err := b.Flush(context.Background()); err != nil {
				OnError(fmt.Errorf("bulk flush (timer): %w", err))
			}
		})
	}
	b.mu.Unlock()
	if full {
		return b.Flush(ctx)
	}
	return nil
}

// Search delegates to the wrapped indexer (bulk affects writes only).
func (b *BulkAccumulator) Search(ctx context.Context, tenantID, query string, limit int) ([]Event, error) {
	return b.inner.Search(ctx, tenantID, query, limit)
}

// Flush swaps out the pending buffer and bulk-indexes it. A failed flush
// re-queues the docs (once per failure — they stay bounded by maxDocs
// growth only between failures; the durable chain + reindex bound the
// worst case regardless).
func (b *BulkAccumulator) Flush(ctx context.Context) error {
	b.mu.Lock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if len(b.pending) == 0 {
		b.mu.Unlock()
		return nil
	}
	docs := b.pending
	b.pending = nil
	b.mu.Unlock()

	err := b.inner.BulkIndex(ctx, docs)
	b.mu.Lock()
	b.flushCalls++
	if err == nil {
		b.flushedDocs += int64(len(docs))
	} else {
		// Re-queue ahead of anything buffered meanwhile; cap runaway
		// growth by dropping the re-queue when the buffer is already
		// beyond maxDocs (the durable chain + reindex repair cover it).
		if len(b.pending)+len(docs) <= 2*b.maxDocs {
			b.pending = append(docs, b.pending...)
		}
	}
	b.mu.Unlock()
	return err
}

// Close stops the timer and flushes whatever remains. Idempotent; after
// Close, Index degrades to the direct per-event path so nothing is
// dropped during the drain window.
func (b *BulkAccumulator) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return b.Flush(ctx)
}

// Stats reports (docs bulk-indexed, _bulk round-trips) — the batching
// efficiency signal: round-trips should be orders of magnitude below
// doc count on a busy chain.
func (b *BulkAccumulator) Stats() (docs, flushCalls int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flushedDocs, b.flushCalls
}

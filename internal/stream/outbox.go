package stream

// Wave 32 (fund-flow atomicity): the transactional-outbox relay.
//
// store.LedgerRepo.SaveEntry queues every ledger.entry.posted event in
// the ledger_outbox table inside the SAME transaction as the journal
// commit, so a committed posting can never lose its event to a broker
// outage or a crash-between-commit-and-publish. This relay drains the
// queue: poll unpublished rows, publish each to the event backbone, and
// mark published_at only after the publish returns nil.
//
// Delivery semantics: at-least-once, by design.
//   - The happy-path direct publish (engine SetBus fanout) is unchanged,
//     so under a healthy backbone most rows are published twice: once
//     directly, once here. The relay sets AggregateID = ledger entry id
//     and the payload is the single canonical PostedEventPayload shape,
//     so consumers dedupe on (topic, aggregate_id).
//   - A publish failure marks attempts++/last_error and the row is
//     retried next tick forever — the relay never drops an event.
//
// Run exactly one relay per database (member-svc owns it; all four
// ledger-writing services share the same journal database, so one
// drainer covers every writer). Running two is wasteful but safe:
// double publish collapses at the idempotent consumer.

import (
	"context"
	"log"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/store"
)

// OutboxStore is the drain side of the transactional outbox, satisfied
// by *store.LedgerRepo. Interface-sized for hermetic tests.
type OutboxStore interface {
	FetchUnpublishedOutbox(ctx context.Context, limit int) ([]store.OutboxRow, error)
	MarkOutboxPublished(ctx context.Context, id int64) error
	MarkOutboxFailed(ctx context.Context, id int64, pubErr error) error
}

// OutboxPublisher publishes one queued event. It must return a non-nil
// error when the backbone did NOT accept the event; nil means the event
// is durably handed off and the row may be marked published.
type OutboxPublisher func(ctx context.Context, row store.OutboxRow) error

// KafkaOutboxPublisher adapts the Kafka Publisher to the relay. The
// envelope keeps AggregateID = entry id (the consumer dedupe key) and a
// deterministic "outbox-<entry>" ID so relay replays are recognizable in
// the topic log and double-deliveries collapse pairwise.
func KafkaOutboxPublisher(p *Publisher) OutboxPublisher {
	return func(ctx context.Context, row store.OutboxRow) error {
		return p.Publish(ctx, events.Envelope{
			ID:          "outbox-" + row.EntryID,
			Topic:       row.Topic,
			TenantID:    row.TenantID,
			AggregateID: row.EntryID,
			Actor:       "ledger",
			OccurredAt:  row.CreatedAt,
			Payload:     row.Payload,
		})
	}
}

// OutboxRelay drains the ledger outbox to the event backbone.
type OutboxRelay struct {
	store    OutboxStore
	publish  OutboxPublisher
	interval time.Duration
	batch    int
}

// NewOutboxRelay builds the relay. interval <= 0 defaults to 1s (the
// outbox is the latency backstop, not the hot path); batch <= 0 defaults
// to 500 rows per tick.
func NewOutboxRelay(s OutboxStore, pub OutboxPublisher, interval time.Duration, batch int) *OutboxRelay {
	if interval <= 0 {
		interval = time.Second
	}
	if batch <= 0 {
		batch = 500
	}
	return &OutboxRelay{store: s, publish: pub, interval: interval, batch: batch}
}

// Run polls until ctx is cancelled. A poll error (database down) is
// logged and retried next tick — the relay must never take the service
// down with it; the journal is unaffected either way.
func (r *OutboxRelay) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	// Drain once immediately so a backlog from downtime starts clearing
	// at boot instead of one interval later.
	r.drainOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.drainOnce(ctx)
		}
	}
}

// drainOnce publishes up to one batch of unpublished rows. Exported-test
// seam: the ticker loop is a thin wrapper around this method.
func (r *OutboxRelay) drainOnce(ctx context.Context) {
	rows, err := r.store.FetchUnpublishedOutbox(ctx, r.batch)
	if err != nil {
		log.Printf("[outbox] fetch unpublished failed: %v", err)
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if err := r.publish(ctx, row); err != nil {
			log.Printf("[outbox] publish %s (entry=%s) failed: %v", row.Topic, row.EntryID, err)
			if merr := r.store.MarkOutboxFailed(ctx, row.ID, err); merr != nil {
				log.Printf("[outbox] mark-failed id=%d failed: %v", row.ID, merr)
			}
			continue
		}
		if err := r.store.MarkOutboxPublished(ctx, row.ID); err != nil {
			// The event IS published; only the bookkeeping failed. Next
			// tick re-publishes it (at-least-once) and the idempotent
			// consumer drops the duplicate.
			log.Printf("[outbox] mark-published id=%d failed (will re-publish once): %v", row.ID, err)
		}
	}
}

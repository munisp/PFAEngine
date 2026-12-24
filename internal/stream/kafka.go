// Package stream binds the event backbone to Kafka (AR-01). Falls back to
// the in-process bus when KAFKA_BROKERS is unset (dev/tests).
package stream

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/munisp/pfaengine/internal/events"
)

// Publisher publishes envelopes to Kafka topics.
type Publisher struct {
	writers map[string]*kafka.Writer
	brokers []string
}

func NewPublisher(brokersCSV string) *Publisher {
	return &Publisher{writers: map[string]*kafka.Writer{}, brokers: strings.Split(brokersCSV, ",")}
}

func (p *Publisher) writerFor(topic string) *kafka.Writer {
	if w, ok := p.writers[topic]; ok {
		return w
	}
	w := &kafka.Writer{
		Addr:         kafka.TCP(p.brokers...),
		Topic:        topic,
		Balancer:     &kafka.Hash{}, // key-partitioned: per-aggregate ordering
		BatchTimeout: 10 * time.Millisecond,
		RequiredAcks: kafka.RequireAll, // ledger-grade durability
	}
	p.writers[topic] = w
	return w
}

func (p *Publisher) Publish(ctx context.Context, e events.Envelope) error {
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return p.writerFor(e.Topic).WriteMessages(ctx, kafka.Message{
		Key:   []byte(e.TenantID + ":" + e.AggregateID),
		Value: body,
	})
}

func (p *Publisher) Close() {
	for _, w := range p.writers {
		_ = w.Close()
	}
}

// BusAdapter adapts Publisher to the events.Publisher shape the engine
// SetBus hooks take (in-process signature, no ctx). Publish failures are
// logged and swallowed so a Kafka outage never breaks an engine's state
// transition; the in-memory engine state remains the authority and the
// event log replays on recovery.
type BusAdapter struct{ p *Publisher }

func (p *Publisher) BusAdapter() BusAdapter { return BusAdapter{p: p} }

func (a BusAdapter) Publish(e events.Envelope) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.p.Publish(ctx, e); err != nil {
		log.Printf("[stream] publish %s (id=%s) failed: %v", e.Topic, e.ID, err)
	}
}

// Subscribe consumes a topic group into a handler. Connection/read
// failures are logged and retried with exponential backoff (capped at 5s)
// until ctx is cancelled — a broker that is down at boot must never kill
// the process or permanently stop consumption (lazy connect).
func Subscribe(ctx context.Context, brokersCSV, topic, group string, handle func(events.Envelope)) {
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  strings.Split(brokersCSV, ","),
		Topic:    topic,
		GroupID:  groupID(group, topic),
		MinBytes: 1, MaxBytes: 10 << 20,
		CommitInterval: time.Second,
	})
	go func() {
		defer r.Close()
		backoff := 100 * time.Millisecond
		for {
			m, err := r.ReadMessage(ctx)
			if err != nil {
				if ctx.Err() != nil {
					log.Printf("[stream] %s reader stopped: %v", topic, ctx.Err())
					return
				}
				log.Printf("[stream] %s read error (retry in %s): %v", topic, backoff, err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 5*time.Second {
					backoff *= 2
				}
				continue
			}
			backoff = 100 * time.Millisecond
			var e events.Envelope
			if err := json.Unmarshal(m.Value, &e); err != nil {
				log.Printf("[stream] bad envelope on %s: %v", topic, err)
				continue
			}
			handle(e)
		}
	}()
}

func groupID(base, topic string) string { return base + "-" + topic }

// Consumer is the broker-backed subscription seam (Wave 5): an
// implementation delivers each envelope published to a topic group into
// handle at-least-once until ctx is cancelled. Services that only need
// the publish path take the Publisher's BusAdapter; services that also
// consume depend on this interface so the consumption logic is testable
// without a broker (fake Consumer in unit tests, KafkaConsumer in prod).
type Consumer interface {
	Subscribe(ctx context.Context, topic, group string, handle func(events.Envelope))
}

// KafkaConsumer binds the package-level resilient Subscribe loop (lazy
// connect, exponential-backoff retry, graceful ctx shutdown) to the
// Consumer seam with the broker list captured once.
type KafkaConsumer struct{ Brokers string }

// NewConsumer returns the production Consumer for a CSV broker list.
func NewConsumer(brokersCSV string) KafkaConsumer { return KafkaConsumer{Brokers: brokersCSV} }

func (c KafkaConsumer) Subscribe(ctx context.Context, topic, group string, handle func(events.Envelope)) {
	Subscribe(ctx, c.Brokers, topic, group, handle)
}

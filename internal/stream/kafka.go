// Package stream binds the event backbone to Kafka (AR-01). Falls back to
// the in-process bus when KAFKA_BROKERS is unset (dev/tests).
//
// Producer tuning (Wave 17, codec tunable Wave 31): each per-topic
// kafka.Writer batches up to KAFKA_PRODUCER_BATCH_SIZE messages
// (default 100) or KAFKA_PRODUCER_BATCH_TIMEOUT_MS (default 10ms),
// compresses batches with KAFKA_PRODUCER_COMPRESSION (lz4|snappy|gzip|
// zstd|none, default lz4), and requires acks from all in-sync replicas
// (KAFKA_PRODUCER_REQUIRED_ACKS, default -1 = all). Broker-side knobs
// live in deploy/tuning/kafka.properties.
package stream

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/munisp/pfaengine/internal/events"
)

// Producer tuning env knobs. Malformed values are fail-closed: the
// default is kept and a warning is logged (never panic on operator
// typos — a mis-set env must not take down the event path).
const (
	// envBatchSize (KAFKA_PRODUCER_BATCH_SIZE) caps messages per batch.
	// Batching amortizes per-request broker round-trips; keys are
	// tenant:aggregate so the Hash balancer keeps per-aggregate order
	// inside a batch.
	envBatchSize = "KAFKA_PRODUCER_BATCH_SIZE"
	// envBatchTimeoutMS (KAFKA_PRODUCER_BATCH_TIMEOUT_MS) bounds how
	// long a partial batch waits before flushing (linger).
	envBatchTimeoutMS = "KAFKA_PRODUCER_BATCH_TIMEOUT_MS"
	// envRequiredAcks (KAFKA_PRODUCER_REQUIRED_ACKS) mirrors kafka-go:
	// -1 = all ISR (ledger-grade durability, default), 1 = leader only,
	// 0 = none. Lower durability should only ever be set for
	// replayable, non-ledger topics.
	envRequiredAcks = "KAFKA_PRODUCER_REQUIRED_ACKS"
	// envCompression (KAFKA_PRODUCER_COMPRESSION) selects the batch
	// codec: lz4 (default; cheap CPU, big win on JSON envelopes),
	// snappy, gzip, zstd, or none (CPU-bound producers / tiny batches).
	// Unknown values are fail-closed to lz4 with a logged warning.
	envCompression = "KAFKA_PRODUCER_COMPRESSION"
)

// Producer defaults. RequiredAcks=-1 pairs with broker-side
// min.insync.replicas=2 / replication.factor=3 in prod (see
// deploy/tuning/kafka.properties).
const (
	defaultBatchSize      = 100
	defaultBatchTimeoutMS = 10
	defaultRequiredAcks   = int(kafka.RequireAll) // -1
)

// compressionFromEnv parses KAFKA_PRODUCER_COMPRESSION (Wave 31).
// Fail-closed to lz4 (the Wave 17 default) on any unknown value, with
// a loud log — never panic on operator typos.
func compressionFromEnv() kafka.Compression {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envCompression))) {
	case "", "lz4":
		return kafka.Lz4
	case "snappy":
		return kafka.Snappy
	case "gzip":
		return kafka.Gzip
	case "zstd":
		return kafka.Zstd
	case "none", "off", "0":
		return 0
	default:
		raw := os.Getenv(envCompression)
		log.Printf("[stream] %s=%q invalid (want lz4|snappy|gzip|zstd|none); using lz4", envCompression, raw)
		return kafka.Lz4
	}
}

// envIntOr returns the env var parsed as an int, or def when the var
// is unset, malformed, or outside [min, max] — fail-closed with a
// logged warning so operator typos never crash the service.
func envIntOr(name string, def, min, max int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < min || v > max {
		log.Printf("[stream] %s=%q invalid (want %d..%d); using default %d", name, raw, min, max, def)
		return def
	}
	return v
}

// Publisher publishes envelopes to Kafka topics.
type Publisher struct {
	writers      map[string]*kafka.Writer
	brokers      []string
	batchSize    int
	batchTimeout time.Duration
	requiredAcks kafka.RequiredAcks
	compression  kafka.Compression
}

func NewPublisher(brokersCSV string) *Publisher {
	return &Publisher{
		writers:      map[string]*kafka.Writer{},
		brokers:      strings.Split(brokersCSV, ","),
		batchSize:    envIntOr(envBatchSize, defaultBatchSize, 1, 100000),
		batchTimeout: time.Duration(envIntOr(envBatchTimeoutMS, defaultBatchTimeoutMS, 1, 60000)) * time.Millisecond,
		requiredAcks: kafka.RequiredAcks(envIntOr(envRequiredAcks, defaultRequiredAcks, -1, 1)),
		compression:  compressionFromEnv(),
	}
}

func (p *Publisher) writerFor(topic string) *kafka.Writer {
	if w, ok := p.writers[topic]; ok {
		return w
	}
	w := &kafka.Writer{
		Addr:         kafka.TCP(p.brokers...),
		Topic:        topic,
		Balancer:     &kafka.Hash{}, // key-partitioned: per-aggregate ordering
		BatchSize:    p.batchSize,
		BatchTimeout: p.batchTimeout,
		Compression:  p.compression, // KAFKA_PRODUCER_COMPRESSION, default lz4
		RequiredAcks: p.requiredAcks,
		// kafka-go defaults AllowAutoTopicCreation=false, which made every
		// first publish to a not-yet-existing topic fail with
		// UnknownTopicOrPartition even on brokers with
		// auto.create.topics.enable=true (the dev compose default) — the
		// BusAdapter would then silently drop events (fail-soft). Allow the
		// broker to auto-create; hardened prod brokers that pre-create
		// topics and disable auto-creation are unaffected by this flag.
		AllowAutoTopicCreation: true,
	}
	p.writers[topic] = w
	return w
}

// Publish writes one envelope. Backpressure: WriteMessages is
// synchronous (Async=false) — it blocks until the batch containing the
// message is acknowledged or ctx expires, so a slow broker slows the
// caller rather than growing memory. Callers that must never block (the
// in-process engine bus) go through BusAdapter, which bounds the wait
// at 5s and drops+logs on timeout; the engine state and the Postgres
// journal remain authoritative and the event log replays on recovery.
func (p *Publisher) Publish(ctx context.Context, e events.Envelope) error {
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	msg := kafka.Message{
		Key:   []byte(e.TenantID + ":" + e.AggregateID),
		Value: body,
	}
	err = p.writerFor(e.Topic).WriteMessages(ctx, msg)
	// Live-found (Wave verify): on brokers with auto.create.topics.enable
	// the FIRST publish to a not-yet-existing topic races asynchronous
	// topic creation and comes back UnknownTopicOrPartition even though
	// the topic is created a moment later. Retry once after a short wait
	// — bounded by ctx (BusAdapter caps the wait at 5s, and a hardened
	// broker without auto-creation just fails twice, same as before).
	if errors.Is(err, kafka.UnknownTopicOrPartition) {
		select {
		case <-ctx.Done():
			return err
		case <-time.After(500 * time.Millisecond):
		}
		err = p.writerFor(e.Topic).WriteMessages(ctx, msg)
	}
	return err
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
		// Live-found (Wave verify): when the consumer group joins before
		// the topic exists (dev auto-create, or a topic provisioned after
		// the service boots), the member is assigned ZERO partitions and
		// starves silently until the next rebalance — which never comes on
		// its own. Watching for partition changes (incl. 0->1 when the
		// topic is auto-created) triggers that rebalance; interval
		// defaults to 5s.
		WatchPartitionChanges: true,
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

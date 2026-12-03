package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
)

// Kafka ships events to Kafka without ever blocking the caller: Emit puts the event on a
// bounded channel, a single goroutine hands events to the client, and anything that does
// not fit, or fails delivery, is dropped and counted (ADR 0002, ADR 0004).
type Kafka struct {
	cl    *kgo.Client
	topic string
	ch    chan record
	m     *metrics.Metrics
	log   *slog.Logger

	mu     sync.RWMutex
	closed bool
	done   chan struct{}
}

// KafkaOptions configure the producer.
type KafkaOptions struct {
	Brokers []string
	Topic   string
	Buffer  int // events held in memory while Kafka is slow or down
}

// NewKafka creates the producer. It does not contact the brokers, so a Kafka outage at
// startup does not stop the gateway.
func NewKafka(o KafkaOptions, m *metrics.Metrics, log *slog.Logger) (*Kafka, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(o.Brokers...),
		kgo.DefaultProduceTopic(o.Topic),
		kgo.AllowAutoTopicCreation(),
		kgo.ProducerLinger(20*time.Millisecond),
		kgo.ProducerBatchCompression(kgo.ZstdCompression(), kgo.Lz4Compression(), kgo.NoCompression()),
		kgo.MaxBufferedRecords(o.Buffer),
		kgo.RecordDeliveryTimeout(30*time.Second),
		kgo.RequiredAcks(kgo.LeaderAck()), // analytics events: leader ack is enough
		kgo.DisableIdempotentWrite(),      // required with LeaderAck; ClickHouse dedups on request_id
	)
	if err != nil {
		return nil, err
	}
	k := &Kafka{cl: cl, topic: o.Topic, ch: make(chan record, o.Buffer), m: m, log: log, done: make(chan struct{})}
	go k.run()
	return k, nil
}

// record is one queued message.
type record struct {
	topic, key string
	v          any
}

// Emit queues e on the events topic, or drops it when the buffer is full.
func (k *Kafka) Emit(e *Event) { k.Publish(k.topic, e.RequestID, e) }

// Publish queues any JSON-encodable value on a topic, or drops it when the buffer is full.
func (k *Kafka) Publish(topic, key string, v any) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.closed {
		k.m.EventsDropped.WithLabelValues("closed").Inc()
		return
	}
	select {
	case k.ch <- record{topic: topic, key: key, v: v}:
	default:
		k.m.EventsDropped.WithLabelValues("buffer_full").Inc()
	}
}

func (k *Kafka) run() {
	defer close(k.done)
	ctx := context.Background()
	for r := range k.ch {
		b, err := json.Marshal(r.v)
		if err != nil {
			k.m.EventsDropped.WithLabelValues("encode").Inc()
			continue
		}
		// Produce blocks only when the client's own buffer is full; Emit stays
		// non-blocking because it never waits on this goroutine.
		k.cl.Produce(ctx, &kgo.Record{Topic: r.topic, Key: []byte(r.key), Value: b}, func(_ *kgo.Record, err error) {
			if err != nil {
				k.m.EventsDropped.WithLabelValues("produce_error").Inc()
				k.log.Debug("event delivery failed", "err", err)
				return
			}
			k.m.EventsSent.Inc()
		})
	}
}

// Close stops accepting events and flushes what is buffered until ctx expires.
func (k *Kafka) Close(ctx context.Context) {
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return
	}
	k.closed = true
	close(k.ch)
	k.mu.Unlock()
	select {
	case <-k.done:
	case <-ctx.Done():
	}
	if err := k.cl.Flush(ctx); err != nil {
		k.log.Warn("event flush incomplete", "err", err)
	}
	k.cl.Close()
}

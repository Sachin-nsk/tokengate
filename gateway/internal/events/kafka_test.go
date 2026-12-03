package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/money"
)

// With no reachable broker, Emit must return immediately and excess events must be
// dropped and counted rather than block the request path.
func TestKafkaEmitNeverBlocksWhenBrokerIsDown(t *testing.T) {
	m := metrics.New()
	k, err := NewKafka(KafkaOptions{Brokers: []string{"127.0.0.1:1"}, Topic: Topic, Buffer: 10}, m, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for range 10_000 {
		k.Emit(&Event{RequestID: "x"})
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("10k emits took %v", d)
	}
	if dropped := testutil.ToFloat64(m.EventsDropped.WithLabelValues("buffer_full")); dropped < 9000 {
		t.Fatalf("dropped = %v, want most of 10000", dropped)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	k.Close(ctx)
	k.Emit(&Event{}) // after close: dropped, no panic
	if testutil.ToFloat64(m.EventsDropped.WithLabelValues("closed")) != 1 {
		t.Fatal("emit after close not counted")
	}
}

func TestEventJSONShape(t *testing.T) {
	e := Event{
		SchemaVersion: 1, EventTime: Time(time.Date(2026, 12, 3, 10, 4, 5, 123_456_789, time.UTC)),
		RequestID: "id", CostUSD: money.NanoUSD(1500), BaselineUSD: 3 * money.Scale,
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"event_time":"2026-12-03 10:04:05.123"`, `"cost_usd":0.000001500`, `"baseline_cost_usd":3.000000000`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in %s", want, s)
		}
	}
}

package pipeline

import (
	"log/slog"
	"testing"

	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/pricing"
	"github.com/sachin-nsk/tokengate/gateway/internal/proxy"
	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

func testPrices(t *testing.T) *pricing.Table {
	t.Helper()
	tb, err := pricing.New(pricing.File{Version: "v-test", Models: map[string]pricing.Entry{
		"opus":  {Rates: pricing.Rates{Input: "4", Output: "20", CacheRead: "0.20", CacheWrite: "5"}},
		"haiku": {Rates: pricing.Rates{Input: "0.10", Output: "0.50", CacheRead: "0.005", CacheWrite: "0.125"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func TestCostAndBaseline(t *testing.T) {
	p := New(Options{Prices: testPrices(t), Metrics: metrics.New(), Log: slog.New(slog.DiscardHandler)})
	x := &proxy.Exchange{Event: &events.Event{Baseline: "opus"}}
	p.Cost(x, "haiku", usage.Usage{InputTokens: 1000, OutputTokens: 100})
	if x.Event.CostUSD != 150_000 || x.Event.BaselineUSD != 6_000_000 || x.Event.PriceVersion != "v-test" {
		t.Fatalf("event %+v", x.Event)
	}
	// Escalation: second attempt on opus adds its cost; baseline reflects the last attempt.
	p.Cost(x, "opus", usage.Usage{InputTokens: 1000, OutputTokens: 200})
	if x.Event.CostUSD != 150_000+8_000_000 || x.Event.BaselineUSD != 8_000_000 {
		t.Fatalf("after escalation %+v", x.Event)
	}
}

func TestUnknownModelCostsZeroAndBaselineFallsBack(t *testing.T) {
	p := New(Options{Prices: testPrices(t), Metrics: metrics.New(), Log: slog.New(slog.DiscardHandler)})
	x := &proxy.Exchange{Event: &events.Event{Baseline: "mystery"}}
	p.Cost(x, "haiku", usage.Usage{InputTokens: 1000})
	if x.Event.BaselineUSD != x.Event.CostUSD || x.Event.CostUSD != 100_000 {
		t.Fatalf("event %+v", x.Event)
	}
}

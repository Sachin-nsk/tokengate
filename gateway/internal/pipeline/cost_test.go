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

func TestCostEstimateFlag(t *testing.T) {
	tb, err := pricing.New(pricing.File{Version: "v-test", Models: map[string]pricing.Entry{
		"opus":  {Rates: pricing.Rates{Input: "4", Output: "20"}},
		"haiku": {Rates: pricing.Rates{Input: "0.10", Output: "0.50"}},
		"local": {Estimate: true, Rates: pricing.Rates{Input: "0", Output: "0"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := New(Options{Prices: tb, Metrics: metrics.New(), Log: slog.New(slog.DiscardHandler)})
	u := usage.Usage{InputTokens: 100, OutputTokens: 10}

	listed := &proxy.Exchange{Event: &events.Event{Baseline: "opus"}}
	p.Cost(listed, "haiku", u)
	if listed.Event.CostEstimate {
		t.Fatal("a list price is not an estimate")
	}

	local := &proxy.Exchange{Event: &events.Event{Baseline: "opus"}}
	p.Cost(local, "local", u)
	if !local.Event.CostEstimate || local.Event.CostUSD != 0 || local.Event.BaselineUSD == 0 {
		t.Fatalf("local event %+v", local.Event)
	}
	// Escalated from local to a listed model: the total still contains an estimate.
	p.Cost(local, "haiku", u)
	if !local.Event.CostEstimate {
		t.Fatal("escalation must not clear the estimate flag")
	}

	unknown := &proxy.Exchange{Event: &events.Event{Baseline: "opus"}}
	p.Cost(unknown, "mystery", u)
	if unknown.Event.CostEstimate {
		t.Fatal("an unpriced model is counted as a failure, not an estimate")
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

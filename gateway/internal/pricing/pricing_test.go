package pricing

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sachin-nsk/tokengate/gateway/internal/fx"
	"github.com/sachin-nsk/tokengate/gateway/internal/money"
	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

func testTable(t *testing.T) *Table {
	t.Helper()
	rates, err := fx.New(fx.File{Rates: []fx.Rate{{Date: "2026-11-01", Currency: "INR", PerUSD: "80", Revision: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	f := File{Version: "v1", FXDate: "2026-11-02", Models: map[string]Entry{
		"opus":  {Rates: Rates{Input: "4", Output: "20", CacheRead: "0.20", CacheWrite: "5"}},
		"haiku": {Rates: Rates{Input: "0.10", Output: "0.50", CacheRead: "0.005", CacheWrite: "0.125"}},
		"local": {Currency: "INR", Estimate: true, Rates: Rates{Input: "8", Output: "16"}},
	}}
	long := f.Models["haiku"]
	long.LongContext = &struct {
		AboveInputTokens int64 `yaml:"above_input_tokens"`
		Rates            `yaml:",inline"`
	}{AboveInputTokens: 100_000, Rates: Rates{Input: "0.50", Output: "2.50"}}
	f.Models["haiku"] = long
	tb, err := New(f, rates)
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func TestCost(t *testing.T) {
	tb := testTable(t)
	tests := []struct {
		name  string
		model string
		u     usage.Usage
		want  money.NanoUSD
		ok    bool
	}{
		// 1,000 in × $4 + 500 out × $20 = $0.004 + $0.01
		{"opus plain", "opus", usage.Usage{InputTokens: 1000, OutputTokens: 500}, 14_000_000, true},
		// cache: 100 in $0.0004, 9,000 read × $0.20 = $0.0018, 1,000 write × $5 = $0.005, 10 out = $0.0002
		{"opus cached", "opus", usage.Usage{InputTokens: 100, CacheReadTokens: 9000, CacheWriteTokens: 1000, OutputTokens: 10}, 7_400_000, true},
		// below the long-context threshold
		{"haiku short", "haiku", usage.Usage{InputTokens: 100_000, OutputTokens: 1000}, 10_500_000, true},
		// above: 100,001 × $0.50 + 1,000 × $2.50
		{"haiku long", "haiku", usage.Usage{InputTokens: 100_001, OutputTokens: 1000}, 52_500_500, true},
		// INR 8 per MTok at 80 INR/USD = $0.10 per MTok
		{"local inr", "local", usage.Usage{InputTokens: 1_000_000}, 100_000_000, true},
		{"unknown", "gpt", usage.Usage{InputTokens: 10}, 0, false},
	}
	for _, tt := range tests {
		got, ok := tb.Cost(tt.model, tt.u)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: got %d (%s) ok=%v, want %d", tt.name, got, got, ok, tt.want)
		}
	}
	if !tb.Estimate("local") || tb.Estimate("opus") {
		t.Error("estimate flag wrong")
	}
}

func TestBaselinePricesCachedTokensAsInput(t *testing.T) {
	tb := testTable(t)
	served := usage.Usage{InputTokens: 100, CacheReadTokens: 9000, CacheWriteTokens: 900, OutputTokens: 50}
	got, ok := tb.Baseline("opus", served)
	// 10,000 input × $4 + 50 × $20 = $0.04 + $0.001
	if !ok || got != 41_000_000 {
		t.Fatalf("baseline %s ok=%v", got, ok)
	}
	actual, _ := tb.Cost("haiku", served)
	if actual >= got {
		t.Fatalf("haiku with cache (%s) should be cheaper than the opus baseline (%s)", actual, got)
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New(File{}, nil); err == nil {
		t.Error("missing version accepted")
	}
	if _, err := New(File{Version: "v", Models: map[string]Entry{"m": {Rates: Rates{Input: "abc"}}}}, nil); err == nil {
		t.Error("bad price accepted")
	}
	if _, err := New(File{Version: "v", Models: map[string]Entry{"m": {Currency: "INR", Rates: Rates{Input: "1"}}}}, nil); err == nil {
		t.Error("INR price without FX accepted")
	}
}

// The committed price and FX tables must load.
func TestRepositoryTablesLoad(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	deploy := filepath.Join(filepath.Dir(file), "..", "..", "..", "deploy")
	rates, err := fx.Load(filepath.Join(deploy, "fx.yaml"))
	if err != nil {
		t.Skipf("deploy dir not mounted: %v", err)
	}
	tb, err := Load(filepath.Join(deploy, "prices.yaml"), rates)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5"} {
		if !tb.Known(m) {
			t.Errorf("%s missing from prices.yaml", m)
		}
	}
}

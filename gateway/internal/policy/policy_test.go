package policy

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/config"
	"github.com/sachin-nsk/tokengate/gateway/internal/fx"
)

var models = map[string]config.Model{
	"claude-haiku-5-5":  {Upstream: "anthropic", PromptCache: true, Effort: true, Tier: 1},
	"claude-sonnet-5-5": {Upstream: "anthropic", PromptCache: true, Effort: true, Tier: 2},
	"claude-opus-5-5":   {Upstream: "anthropic", PromptCache: true, Effort: true, Tier: 3},
	"qwen2.5:0.5b":      {Upstream: "ollama"},
}

func rates(t *testing.T) *fx.Table {
	t.Helper()
	tb, err := fx.New(fx.File{Rates: []fx.Rate{{Date: "2026-11-01", Currency: "INR", PerUSD: "80", Revision: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

var now = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

const valid = `
version: v1
features:
  ticket-classifier:
    baseline_model: claude-opus-5-5
    route: {mode: rules, model: claude-haiku-5-5, effort: low}
    response_cache: {enabled: true, ttl: 24h}
    prompt_cache: auto
    shadow_sample_rate: 0.05
    budget: {amount: "1600", currency: INR, per: day}
    rate_limit: {requests_per_minute: 600}
    escalation: {on: [max_tokens, invalid_json], to: claude-sonnet-5-5}
  local-tagger:
    route: {mode: rules, model: "qwen2.5:0.5b"}
  support-chat:
    baseline_model: claude-opus-5-5
    route: {mode: learned, candidates: [claude-haiku-5-5, claude-sonnet-5-5, claude-opus-5-5], status: candidate}
`

func TestParseValid(t *testing.T) {
	s, err := Parse([]byte(valid), models, rates(t), now)
	if err != nil {
		t.Fatal(err)
	}
	tc := s.Lookup("ticket-classifier")
	if tc.Route.Mode != ModeRules || !tc.Route.Active() || tc.ResponseCache.TTL != 24*time.Hour || tc.PromptCache != "auto" {
		t.Errorf("ticket-classifier: %+v", tc)
	}
	if tc.Budget.USD != 20_000_000_000 { // 1600 INR at 80 = $20
		t.Errorf("budget USD = %d", tc.Budget.USD)
	}
	if !tc.Escalation.Has(TriggerInvalidJSON) || tc.Escalation.Has(TriggerRefusal) {
		t.Errorf("escalation triggers wrong")
	}
	if g := tc.Route.Gate; g.MinSamples != 200 || g.MinWinOrTie != 0.95 {
		t.Errorf("gate defaults %+v", g)
	}
	sc := s.Lookup("support-chat")
	if sc.Route.Active() || sc.Route.Threshold != 0.9 {
		t.Errorf("candidate route must not be active: %+v", sc.Route)
	}
	if d := s.Lookup("unknown-feature"); d != s.Default || d.Route.Mode != ModePassthrough || d.PromptCache != "off" {
		t.Errorf("default policy %+v", d)
	}
	if !s.Known("local-tagger") || s.Known("nope") {
		t.Error("Known wrong")
	}
}

func TestParseRejects(t *testing.T) {
	tests := map[string]string{
		"unknown field":          "features: {a: {rout: {mode: rules}}}",
		"unknown model":          "features: {a: {route: {mode: rules, model: gpt-x}}}",
		"cache on local model":   "features: {a: {prompt_cache: auto, route: {mode: rules, model: 'qwen2.5:0.5b'}}}",
		"effort on local model":  "features: {a: {route: {mode: rules, model: 'qwen2.5:0.5b', effort: low}}}",
		"bad effort":             "features: {a: {route: {mode: rules, model: claude-haiku-5-5, effort: turbo}}}",
		"rules without model":    "features: {a: {route: {mode: rules}}}",
		"learned one candidate":  "features: {a: {route: {mode: learned, candidates: [claude-haiku-5-5]}}}",
		"bad mode":               "features: {a: {route: {mode: magic}}}",
		"bad status":             "features: {a: {route: {mode: rules, model: claude-haiku-5-5, status: maybe}}}",
		"cache without ttl":      "features: {a: {response_cache: {enabled: true}}}",
		"sample rate":            "features: {a: {shadow_sample_rate: 2}}",
		"gate without sampling":  "features: {a: {route: {mode: rules, model: claude-haiku-5-5, gate: {auto_promote: true}}}}",
		"budget period":          "features: {a: {budget: {amount: '5', per: week}}}",
		"budget currency no fx":  "features: {a: {budget: {amount: '5', currency: JPY, per: day}}}",
		"zero budget":            "features: {a: {budget: {amount: '0', per: day}}}",
		"bad trigger":            "features: {a: {escalation: {on: [timeout]}}}",
		"escalate to cache-less": "features: {a: {prompt_cache: auto, escalation: {on: [max_tokens], to: 'qwen2.5:0.5b'}}}",
		"bad feature name":       "features: {'Bad Name': {}}",
		"rate limit":             "features: {a: {rate_limit: {requests_per_minute: 0}}}",
		"unknown baseline":       "features: {a: {baseline_model: gpt-x}}",
	}
	for name, y := range tests {
		if _, err := Parse([]byte(y), models, rates(t), now); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestEmptyFileIsAllPassthrough(t *testing.T) {
	s, err := Parse(nil, models, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if s.Lookup("x").Route.Mode != ModePassthrough {
		t.Fatal("default must be passthrough")
	}
}

func TestStoreKeepsLastGoodOnBadReload(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "policies.yaml")
	write := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(valid)
	var oks, fails atomic.Int32
	st, err := NewStore(p, models, rates(t), slog.New(slog.DiscardHandler), func(ok bool) {
		if ok {
			oks.Add(1)
		} else {
			fails.Add(1)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go st.Watch(ctx, 10*time.Millisecond)

	write(strings.Replace(valid, "version: v1", "version: v2", 1))
	waitFor(t, func() bool { return st.Current().Version == "v2" })

	write("features: {a: {route: {mode: magic}}}") // invalid
	waitFor(t, func() bool { return fails.Load() >= 1 })
	if st.Current().Version != "v2" {
		t.Fatalf("bad file replaced good policies: %q", st.Current().Version)
	}
	if oks.Load() < 2 {
		t.Fatalf("oks = %d", oks.Load())
	}
}

func TestNewStoreFailsWithoutGoodFile(t *testing.T) {
	if _, err := NewStore(filepath.Join(t.TempDir(), "missing.yaml"), models, nil, slog.New(slog.DiscardHandler), nil); err == nil {
		t.Fatal("expected an error")
	}
}

// The committed policies must validate against the committed capability table.
func TestRepositoryPoliciesAreValid(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	deploy := filepath.Join(filepath.Dir(file), "..", "..", "..", "deploy")
	b, err := os.ReadFile(filepath.Join(deploy, "policies.yaml"))
	if err != nil {
		t.Skipf("deploy dir not available: %v", err)
	}
	t.Setenv("TOKENGATE_UPSTREAM_URL", "http://x")
	t.Setenv("TOKENGATE_OLLAMA_URL", "http://y")
	cfg, err := config.LoadFile(filepath.Join(deploy, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	fxt, err := fx.Load(filepath.Join(deploy, "fx.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(b, cfg.Models, fxt, now); err != nil {
		t.Fatal(err)
	}
	examples, _ := filepath.Glob(filepath.Join(deploy, "examples", "policies*.yaml"))
	if len(examples) == 0 {
		t.Fatal("no example policies found")
	}
	for _, p := range examples {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(b, cfg.Models, fxt, now); err != nil {
			t.Errorf("%s: %v", filepath.Base(p), err)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Package pricing prices provider-reported usage. Prices come from a versioned table
// (deploy/prices.yaml); every event records the version it was priced with.
package pricing

import (
	"fmt"
	"os"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/sachin-nsk/tokengate/gateway/internal/fx"
	"github.com/sachin-nsk/tokengate/gateway/internal/money"
	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

// File is the YAML price table. Prices are per million tokens in the entry's currency
// (default USD); non-USD entries are converted with the FX table at load time.
type File struct {
	Version string           `yaml:"version"`
	Source  string           `yaml:"source"`
	FXDate  string           `yaml:"fx_date"` // date whose FX rates convert non-USD entries
	Models  map[string]Entry `yaml:"models"`
}

// Entry is one model's prices. Estimate marks prices that are not provider list prices
// (local models: electricity or hardware amortisation).
type Entry struct {
	Currency    string `yaml:"currency"`
	Estimate    bool   `yaml:"estimate"`
	Rates       `yaml:",inline"`
	LongContext *struct {
		AboveInputTokens int64 `yaml:"above_input_tokens"`
		Rates            `yaml:",inline"`
	} `yaml:"long_context"`
}

// Rates are decimal strings per million tokens.
type Rates struct {
	Input      string `yaml:"input"`
	Output     string `yaml:"output"`
	CacheRead  string `yaml:"cache_read"`
	CacheWrite string `yaml:"cache_write"`
}

type price struct{ in, out, read, write money.NanoUSD }

type model struct {
	base      price
	long      *price
	longAbove int64
	estimate  bool
}

// Table prices usage for known models.
type Table struct {
	Version string
	models  map[string]model
}

// Load reads a price file, converting non-USD entries with rates.
func Load(path string, rates *fx.Table) (*Table, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	t, err := New(f, rates)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// New builds a table from a parsed file.
func New(f File, rates *fx.Table) (*Table, error) {
	if f.Version == "" {
		return nil, fmt.Errorf("version is required")
	}
	var fxDay time.Time
	if f.FXDate != "" {
		d, err := time.Parse(time.DateOnly, f.FXDate)
		if err != nil {
			return nil, fmt.Errorf("fx_date: %w", err)
		}
		fxDay = d
	}
	t := &Table{Version: f.Version, models: map[string]model{}}
	for name, e := range f.Models {
		cur := e.Currency
		if cur == "" {
			cur = "USD"
		}
		conv := func(field, s string) (money.NanoUSD, error) {
			if s == "" {
				return 0, nil
			}
			if cur == "USD" {
				return money.Parse(s)
			}
			if rates == nil || fxDay.IsZero() {
				return 0, fmt.Errorf("model %s: %s prices need fx_date and an FX table", name, cur)
			}
			return rates.ToUSD(s, cur, fxDay)
		}
		parse := func(r Rates) (price, error) {
			var p price
			var err error
			for _, x := range []struct {
				field, val string
				dst        *money.NanoUSD
			}{{"input", r.Input, &p.in}, {"output", r.Output, &p.out}, {"cache_read", r.CacheRead, &p.read}, {"cache_write", r.CacheWrite, &p.write}} {
				if *x.dst, err = conv(x.field, x.val); err != nil {
					return p, fmt.Errorf("model %s %s: %w", name, x.field, err)
				}
			}
			return p, nil
		}
		base, err := parse(e.Rates)
		if err != nil {
			return nil, err
		}
		m := model{base: base, estimate: e.Estimate}
		if e.LongContext != nil {
			long, err := parse(e.LongContext.Rates)
			if err != nil {
				return nil, err
			}
			if e.LongContext.AboveInputTokens <= 0 {
				return nil, fmt.Errorf("model %s: long_context.above_input_tokens must be positive", name)
			}
			m.long, m.longAbove = &long, e.LongContext.AboveInputTokens
		}
		t.models[name] = m
	}
	return t, nil
}

func (m model) rates(promptTokens int64) price {
	if m.long != nil && promptTokens > m.longAbove {
		return *m.long
	}
	return m.base
}

// Known reports whether the model has a price.
func (t *Table) Known(model string) bool {
	_, ok := t.models[model]
	return ok
}

// Estimate reports whether a model's price is an estimate rather than a list price.
func (t *Table) Estimate(model string) bool { return t.models[model].estimate }

// Cost prices usage on the model that served it. Unknown models cost 0 and ok is false.
func (t *Table) Cost(model string, u usage.Usage) (cost money.NanoUSD, ok bool) {
	m, ok := t.models[model]
	if !ok {
		return 0, false
	}
	p := m.rates(promptTokens(u))
	return money.PerMTok(p.in, u.InputTokens) + money.PerMTok(p.out, u.OutputTokens) +
		money.PerMTok(p.read, u.CacheReadTokens) + money.PerMTok(p.write, u.CacheWriteTokens), true
}

// Baseline prices the same usage as if it had been sent to baselineModel with no prompt
// caching: every cached input token is priced as plain input (ADR 0006).
func (t *Table) Baseline(baselineModel string, u usage.Usage) (money.NanoUSD, bool) {
	return t.Cost(baselineModel, usage.Usage{InputTokens: promptTokens(u), OutputTokens: u.OutputTokens})
}

func promptTokens(u usage.Usage) int64 {
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

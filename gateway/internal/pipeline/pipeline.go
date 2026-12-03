// Package pipeline implements proxy.Hooks: costing, policies, caching, routing, budgets
// and shadow sampling. Every step fails open.
package pipeline

import (
	"log/slog"
	"sync/atomic"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/pricing"
	"github.com/sachin-nsk/tokengate/gateway/internal/proxy"
	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

// Pipeline is the gateway's request pipeline.
type Pipeline struct {
	proxy.NopHooks // steps not implemented here are passthrough

	prices atomic.Pointer[pricing.Table]
	m      *metrics.Metrics
	log    *slog.Logger
}

// Options configure a Pipeline.
type Options struct {
	Prices  *pricing.Table
	Metrics *metrics.Metrics
	Log     *slog.Logger
}

// New returns a Pipeline.
func New(o Options) *Pipeline {
	p := &Pipeline{m: o.Metrics, log: o.Log}
	p.prices.Store(o.Prices)
	return p
}

// Cost adds the price of one attempt to the event. The baseline is the last attempt's
// usage re-priced on the baseline model without caching (ADR 0006); escalations make the
// actual cost include every attempt, which is exactly what they cost.
func (p *Pipeline) Cost(x *proxy.Exchange, model string, u usage.Usage) {
	t := p.prices.Load()
	e := x.Event
	e.PriceVersion = t.Version
	cost, ok := t.Cost(model, u)
	if !ok {
		p.m.DependencyFails.WithLabelValues("price_table", "unknown_model").Inc()
		p.log.Warn("no price for model; cost recorded as 0", "model", model, "request_id", e.RequestID)
	}
	e.CostUSD += cost
	if base, ok := t.Baseline(e.Baseline, u); ok {
		e.BaselineUSD = base
	} else {
		e.BaselineUSD = cost
	}
}

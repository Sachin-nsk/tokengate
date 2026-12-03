// Package metrics defines the gateway's Prometheus metrics. Label values are bounded:
// features unknown to the policy file are reported as "other".
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds all gateway collectors on a private registry.
type Metrics struct {
	reg *prometheus.Registry

	Requests        *prometheus.CounterVec   // feature, served_model, status, route_reason, response_cache
	Duration        *prometheus.HistogramVec // feature
	TTFT            *prometheus.HistogramVec // feature
	Overhead        prometheus.Histogram
	Tokens          *prometheus.CounterVec // feature, model, kind
	CostUSD         *prometheus.CounterVec // feature, model
	BaselineUSD     *prometheus.CounterVec // feature
	InFlight        prometheus.Gauge
	EventsSent      prometheus.Counter
	EventsDropped   *prometheus.CounterVec // reason
	DependencyFails *prometheus.CounterVec // dependency, op
	PrefixChanges   *prometheus.CounterVec // feature
	CacheInjections *prometheus.CounterVec // feature
	Escalations     *prometheus.CounterVec // feature, from_model, reason
	PolicyReloads   *prometheus.CounterVec // result
	BudgetRejects   *prometheus.CounterVec // feature, kind
	ShadowSamples   *prometheus.CounterVec // feature
}

// New registers all collectors, plus Go runtime and process collectors.
func New() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := factory{reg}
	latency := []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120}
	return &Metrics{
		reg: reg,
		Requests: f.counterVec("tokengate_requests_total", "Client requests handled.",
			"feature", "served_model", "status", "route_reason", "response_cache"),
		Duration: f.histVec("tokengate_request_duration_seconds", "Total request duration as seen by the gateway.", latency, "feature"),
		TTFT:     f.histVec("tokengate_ttft_seconds", "Time to the first response byte from the upstream.", latency, "feature"),
		Overhead: f.hist("tokengate_gateway_overhead_seconds", "Time spent in the gateway, excluding the upstream call.",
			[]float64{.0001, .00025, .0005, .001, .0015, .002, .003, .005, .01, .025, .05}),
		Tokens:          f.counterVec("tokengate_tokens_total", "Tokens reported by upstreams.", "feature", "model", "kind"),
		CostUSD:         f.counterVec("tokengate_cost_usd_total", "Cost of served requests in USD (approximate; ClickHouse holds exact values).", "feature", "model"),
		BaselineUSD:     f.counterVec("tokengate_baseline_cost_usd_total", "Counterfactual baseline cost in USD.", "feature"),
		InFlight:        f.gauge("tokengate_in_flight_requests", "Requests currently being handled."),
		EventsSent:      f.counter("tokengate_events_sent_total", "Events delivered to Kafka."),
		EventsDropped:   f.counterVec("tokengate_events_dropped_total", "Events dropped instead of blocking a request.", "reason"),
		DependencyFails: f.counterVec("tokengate_dependency_failures_total", "Failed calls to optional dependencies (failed open).", "dependency", "op"),
		PrefixChanges:   f.counterVec("tokengate_prompt_prefix_changes_total", "Cacheable prompt prefix changed between consecutive requests (cache breaker).", "feature"),
		CacheInjections: f.counterVec("tokengate_prompt_cache_injections_total", "Requests where the gateway added cache_control.", "feature"),
		Escalations:     f.counterVec("tokengate_escalations_total", "Requests retried on a stronger model.", "feature", "from_model", "reason"),
		PolicyReloads:   f.counterVec("tokengate_policy_reloads_total", "Policy file reload attempts.", "result"),
		BudgetRejects:   f.counterVec("tokengate_budget_rejections_total", "Requests rejected by budgets or rate limits.", "feature", "kind"),
		ShadowSamples:   f.counterVec("tokengate_shadow_samples_total", "Requests sampled for shadow evaluation.", "feature"),
	}
}

// Handler serves the registry in the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

type factory struct{ reg *prometheus.Registry }

func (f factory) counterVec(name, help string, labels ...string) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
	f.reg.MustRegister(c)
	return c
}

func (f factory) counter(name, help string) prometheus.Counter {
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
	f.reg.MustRegister(c)
	return c
}

func (f factory) gauge(name, help string) prometheus.Gauge {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
	f.reg.MustRegister(g)
	return g
}

func (f factory) hist(name, help string, buckets []float64) prometheus.Histogram {
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: name, Help: help, Buckets: buckets})
	f.reg.MustRegister(h)
	return h
}

func (f factory) histVec(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: help, Buckets: buckets}, labels)
	f.reg.MustRegister(h)
	return h
}

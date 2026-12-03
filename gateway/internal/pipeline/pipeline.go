// Package pipeline implements proxy.Hooks: costing, policies, caching, routing, budgets
// and shadow sampling. Every step fails open.
package pipeline

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/config"
	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/message"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/policy"
	"github.com/sachin-nsk/tokengate/gateway/internal/pricing"
	"github.com/sachin-nsk/tokengate/gateway/internal/promptcache"
	"github.com/sachin-nsk/tokengate/gateway/internal/proxy"
	"github.com/sachin-nsk/tokengate/gateway/internal/router"
	"github.com/sachin-nsk/tokengate/gateway/internal/state"
	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

// Pipeline is the gateway's request pipeline.
type Pipeline struct {
	prices   atomic.Pointer[pricing.Table]
	policies *policy.Store
	models   map[string]config.Model
	state    *state.Store
	router   *router.Holder
	m        *metrics.Metrics
	log      *slog.Logger
	now      func() time.Time

	lastPrefix sync.Map // feature -> last prompt prefix hash (cache-breaker detection)
}

// Options configure a Pipeline. Only Prices, Metrics and Log are required: without
// policies every feature is passthrough, without State nothing is cached or limited.
type Options struct {
	Prices   *pricing.Table
	Policies *policy.Store
	Models   map[string]config.Model
	State    *state.Store
	Router   *router.Holder
	Metrics  *metrics.Metrics
	Log      *slog.Logger
	Now      func() time.Time
}

// New returns a Pipeline.
func New(o Options) *Pipeline {
	p := &Pipeline{policies: o.Policies, models: o.Models, state: o.State, router: o.Router, m: o.Metrics, log: o.Log, now: o.Now}
	if p.now == nil {
		p.now = time.Now
	}
	p.prices.Store(o.Prices)
	return p
}

// reqState is the pipeline's per-request state, kept in Exchange.Ext.
type reqState struct {
	pol       *policy.Feature
	cacheKey  string
	budgetKey string
	budgetTTL time.Duration
	escalated bool
}

func st(x *proxy.Exchange) *reqState {
	if s, ok := x.Ext.(*reqState); ok {
		return s
	}
	return &reqState{}
}

var passthrough = &policy.Feature{Route: policy.Route{Mode: policy.ModePassthrough}, PromptCache: "off"}

func (p *Pipeline) policyFor(feature string) *policy.Feature {
	if p.policies == nil {
		return passthrough
	}
	return p.policies.Current().Lookup(feature)
}

// Admit applies the feature's policy: limits, routing, effort and prompt caching.
func (p *Pipeline) Admit(ctx context.Context, x *proxy.Exchange) *proxy.Rejection {
	pol := p.policyFor(x.Feature)
	s := &reqState{pol: pol}
	x.Ext = s
	e := x.Event
	if pol.BaselineModel != "" {
		e.Baseline = pol.BaselineModel
	}
	now := p.now().UTC()

	if rl := pol.RateLimit; rl != nil {
		key := "tg:rl:" + x.Identity.KeyID + ":" + x.Feature + ":" + strconv.FormatInt(now.Unix()/60, 10)
		if n, ok := p.state.IncrWindow(ctx, key, time.Minute); ok && n > int64(rl.RequestsPerMinute) {
			p.m.BudgetRejects.WithLabelValues(p.FeatureLabel(x.Feature), "rate_limit").Inc()
			return &proxy.Rejection{Status: http.StatusTooManyRequests, Type: "rate_limit_error",
				Message: "Tokengate rate limit for feature " + x.Feature + " exceeded"}
		}
	}
	if b := pol.Budget; b != nil {
		period, ttl := now.Format("2006-01-02"), 48*time.Hour
		if b.Per == "month" {
			period, ttl = now.Format("2006-01"), 62*24*time.Hour
		}
		s.budgetKey, s.budgetTTL = "tg:budget:"+x.Identity.Tenant+":"+x.Feature+":"+period, ttl
		if spent, ok := p.state.GetInt(ctx, s.budgetKey); ok && spent >= b.USD.Micro() {
			p.m.BudgetRejects.WithLabelValues(p.FeatureLabel(x.Feature), "budget").Inc()
			return &proxy.Rejection{Status: http.StatusTooManyRequests, Type: "rate_limit_error",
				Message: "Tokengate budget for feature " + x.Feature + " is used up for this " + b.Per}
		}
	}

	e.RouterFeatures = router.Features(x.Req)
	p.route(x, pol)

	if pol.PromptCache == "auto" {
		if c, ok := p.models[x.Out.Model]; ok && c.PromptCache && promptcache.Inject(x.Out, c.MinCacheTokens) {
			p.m.CacheInjections.WithLabelValues(p.FeatureLabel(x.Feature)).Inc()
		}
	}
	e.PrefixHash = promptcache.PrefixHash(x.Out)
	if prev, loaded := p.lastPrefix.Swap(x.Feature, e.PrefixHash); loaded && prev != e.PrefixHash {
		p.m.PrefixChanges.WithLabelValues(p.FeatureLabel(x.Feature)).Inc()
	}

	// The exact-match key covers the whole client request plus who asked, so tenants and
	// features never share entries (invariant 4: only opted-in features look it up).
	e.RequestHash = x.Req.Hash(x.Req.Keys(), x.Identity.Tenant, x.Feature)
	if pol.ResponseCache.Enabled && p.state != nil {
		s.cacheKey = "tg:rc:" + e.RequestHash
		e.ResponseCache = events.CacheMiss
	}
	return nil
}

// route rewrites the model and effort for an active route. Candidate and rolled-back
// routes leave traffic on the requested model.
func (p *Pipeline) route(x *proxy.Exchange, pol *policy.Feature) {
	r := pol.Route
	if !r.Active() {
		return
	}
	switch r.Mode {
	case policy.ModeRules:
		x.Out.SetModel(r.Model)
		x.Event.RouteReason = events.RouteRules
	case policy.ModeLearned:
		m := p.router.Current()
		if m == nil {
			x.Out.SetModel(r.Candidates[len(r.Candidates)-1])
		} else {
			choice, _ := m.Choose(r.Candidates, x.Event.RouterFeatures, r.Threshold)
			x.Out.SetModel(choice)
		}
		x.Event.RouteReason = events.RouteLearned
	}
	if r.Effort != "" {
		if setEffort(x.Out, r.Effort) {
			x.Event.Effort = r.Effort
		}
	}
}

// setEffort sets output_config.effort, keeping any other output_config fields.
func setEffort(r *message.Request, effort string) bool {
	cfg := map[string]json.RawMessage{}
	if raw := r.Raw("output_config"); len(raw) > 0 && string(raw) != "null" {
		if json.Unmarshal(raw, &cfg) != nil {
			return false // not an object: leave the client's value alone
		}
	}
	cfg["effort"], _ = json.Marshal(effort)
	b, err := json.Marshal(cfg)
	if err != nil {
		return false
	}
	r.SetRaw("output_config", b)
	return true
}

// cachedEntry is a response cache value.
type cachedEntry struct {
	ContentType string      `json:"ct"`
	Body        []byte      `json:"body"`
	Model       string      `json:"model"`
	StopReason  string      `json:"stop"`
	Usage       usage.Usage `json:"usage"`
}

// Lookup serves an exact response cache hit. The hit costs nothing; its baseline is what
// the request would have cost on the baseline model.
func (p *Pipeline) Lookup(ctx context.Context, x *proxy.Exchange) (*proxy.Cached, bool) {
	s := st(x)
	if s.cacheKey == "" {
		return nil, false
	}
	raw, ok := p.state.Get(ctx, s.cacheKey)
	if !ok {
		return nil, false
	}
	var c cachedEntry
	if err := json.Unmarshal(raw, &c); err != nil {
		p.m.DependencyFails.WithLabelValues("redis", "decode").Inc()
		return nil, false
	}
	t := p.prices.Load()
	x.Event.PriceVersion = t.Version
	if base, ok := t.Baseline(x.Event.Baseline, c.Usage); ok {
		x.Event.BaselineUSD = base
	}
	h := http.Header{}
	h.Set("Content-Type", c.ContentType)
	return &proxy.Cached{Header: h, Body: c.Body, Model: c.Model, StopReason: c.StopReason, Usage: c.Usage}, true
}

// cacheable reports whether a completed answer may be stored: only full, successful ones.
func cacheable(status int, res usage.Result) bool {
	return status == http.StatusOK && res.ErrorType == "" && (res.StopReason == "end_turn" || res.StopReason == "stop_sequence")
}

// maxCachedBytes bounds one response cache entry.
const maxCachedBytes = 4 << 20

// Store saves a buffered answer to the response cache.
func (p *Pipeline) Store(_ context.Context, x *proxy.Exchange, resp *http.Response, raw []byte) {
	s := st(x)
	if s.cacheKey == "" || !cacheable(resp.StatusCode, x.Result) || len(raw) > maxCachedBytes {
		return
	}
	p.put(s, x, resp.Header.Get("Content-Type"), raw, x.Result)
}

func (p *Pipeline) put(s *reqState, x *proxy.Exchange, ct string, body []byte, res usage.Result) {
	b, err := json.Marshal(cachedEntry{ContentType: ct, Body: body, Model: x.Out.Model, StopReason: res.StopReason, Usage: res.Usage})
	if err != nil {
		return
	}
	p.state.SetAsync(s.cacheKey, b, s.pol.ResponseCache.TTL)
}

// StreamRecorder records a streamed answer for the response cache.
func (p *Pipeline) StreamRecorder(x *proxy.Exchange, resp *http.Response) proxy.StreamRecorder {
	s := st(x)
	if s.cacheKey == "" || resp.StatusCode != http.StatusOK {
		return nil
	}
	return &recorder{p: p, s: s, x: x, ct: resp.Header.Get("Content-Type")}
}

type recorder struct {
	p    *Pipeline
	s    *reqState
	x    *proxy.Exchange
	ct   string
	buf  []byte
	over bool
}

func (r *recorder) Write(b []byte) (int, error) {
	if !r.over {
		if len(r.buf)+len(b) > maxCachedBytes {
			r.over, r.buf = true, nil
		} else {
			r.buf = append(r.buf, b...)
		}
	}
	return len(b), nil
}

func (r *recorder) Commit(res usage.Result) {
	if r.over || !cacheable(http.StatusOK, res) {
		return
	}
	r.p.put(r.s, r.x, r.ct, r.buf, res)
}

// Escalate retries a failed cheap answer once on a stronger model (buffered responses
// only; a stream has already reached the client).
func (p *Pipeline) Escalate(_ context.Context, x *proxy.Exchange, status int, res usage.Result) bool {
	s := st(x)
	if s.pol == nil || s.pol.Escalation == nil || s.escalated || status != http.StatusOK {
		return false
	}
	esc := s.pol.Escalation
	reason := ""
	switch {
	case esc.Has(policy.TriggerMaxTokens) && res.StopReason == "max_tokens":
		reason = policy.TriggerMaxTokens
	case esc.Has(policy.TriggerRefusal) && res.StopReason == "refusal":
		reason = policy.TriggerRefusal
	case esc.Has(policy.TriggerInvalidJSON) && !validJSON(res.Text, esc.RequiredKeys):
		reason = policy.TriggerInvalidJSON
	default:
		return false
	}
	target := esc.To
	if target == "" {
		target = x.Event.Baseline
	}
	if target == "" || target == x.Out.Model {
		return false
	}
	p.m.Escalations.WithLabelValues(p.FeatureLabel(x.Feature), x.Out.Model, reason).Inc()
	s.escalated = true
	x.Out.SetModel(target)
	return true
}

// validJSON reports whether text is a JSON object holding the required keys. Answers
// wrapped in a Markdown code fence are accepted.
func validJSON(text string, required []string) bool {
	text = trimFence(text)
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &obj) != nil {
		return false
	}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return false
		}
	}
	return true
}

func trimFence(s string) string {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "```"); ok {
		if body, ok := strings.CutSuffix(rest, "```"); ok {
			if _, after, found := strings.Cut(body, "\n"); found {
				return after // drop the language tag line
			}
			return body
		}
	}
	return s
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

// Finish charges the request to its feature's budget.
func (p *Pipeline) Finish(x *proxy.Exchange) {
	s := st(x)
	if s.budgetKey != "" && x.Event.CostUSD > 0 {
		p.state.IncrByAsync(s.budgetKey, x.Event.CostUSD.Micro(), s.budgetTTL)
	}
}

// FeatureLabel bounds metric cardinality to configured features.
func (p *Pipeline) FeatureLabel(f string) string {
	if p.policies == nil || f == "default" || p.policies.Current().Known(f) {
		return f
	}
	return "other"
}

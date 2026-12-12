// Package pipeline implements proxy.Hooks: costing, policies, caching, routing, budgets
// and shadow sampling. Every step fails open.
package pipeline

import (
	"context"
	"encoding/json"
	"log/slog"
	"math/rand/v2"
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
	samples  events.Publisher
	judgeKey string
	rand     func() float64

	lastPrefix sync.Map                          // feature -> last prompt prefix hash (cache-breaker detection)
	overrides  atomic.Pointer[map[string]string] // feature -> route status set by the promotion controller
}

// RouteStatusKey is the Redis hash of route status overrides (feature -> status), written
// by the admin API on behalf of the promotion controller.
const RouteStatusKey = "tg:route_status"

// ShadowHeader marks a judge replay; it is honoured only for the judge's API key.
const ShadowHeader = "X-Tokengate-Shadow-Of"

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
	// Samples receives shadow samples; nil disables shadow evaluation.
	Samples events.Publisher
	// JudgeKeyID is the API key id whose requests may be marked as shadow replays.
	JudgeKeyID string
	// Rand returns a number in [0,1) for sampling decisions.
	Rand func() float64
}

// New returns a Pipeline.
func New(o Options) *Pipeline {
	p := &Pipeline{policies: o.Policies, models: o.Models, state: o.State, router: o.Router, m: o.Metrics, log: o.Log,
		now: o.Now, samples: o.Samples, judgeKey: o.JudgeKeyID, rand: o.Rand}
	if p.now == nil {
		p.now = time.Now
	}
	if p.rand == nil {
		p.rand = rand.Float64
	}
	if p.judgeKey == "" {
		p.judgeKey = "judge"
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
	shadow    *events.ShadowSample // pending sample, published when the request succeeds
}

// RunOverrides polls route status overrides from Redis until ctx is done. On failure the
// last known overrides stay in force.
func (p *Pipeline) RunOverrides(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if m, ok := p.state.HGetAll(ctx, RouteStatusKey); ok {
			p.overrides.Store(&m)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// BudgetKey is the Redis counter (micro-USD) for a tenant's feature budget in the period
// containing now, and how long the counter is kept.
func BudgetKey(tenant, feature, per string, now time.Time) (string, time.Duration) {
	now = now.UTC()
	period, ttl := now.Format("2006-01-02"), 48*time.Hour
	if per == "month" {
		period, ttl = now.Format("2006-01"), 62*24*time.Hour
	}
	return "tg:budget:" + tenant + ":" + feature + ":" + period, ttl
}

// Override returns the route status override for a feature, if any.
func (p *Pipeline) Override(feature string) (string, bool) {
	if m := p.overrides.Load(); m != nil {
		s, ok := (*m)[feature]
		return s, ok
	}
	return "", false
}

// SetOverrides replaces the known overrides immediately (after an admin write).
func (p *Pipeline) SetOverrides(m map[string]string) { p.overrides.Store(&m) }

// status is the effective route status of a feature.
func (p *Pipeline) status(feature, configured string) string {
	if m := p.overrides.Load(); m != nil {
		if s, ok := (*m)[feature]; ok {
			return s
		}
	}
	return configured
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
	if x.Header.Get(ShadowHeader) != "" && x.Identity.KeyID == p.judgeKey {
		// A judge replay: forwarded as asked, with no limits, cache or routing. Its cost is
		// reported separately as route_reason=shadow. The policy is dropped from the request
		// state so that Escalate cannot swap a candidate's answer for the baseline's.
		e.RouteReason = events.RouteShadow
		s.pol = nil
		return nil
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
		s.budgetKey, s.budgetTTL = BudgetKey(x.Identity.Tenant, x.Feature, b.Per, now)
		if spent, ok := p.state.GetInt(ctx, s.budgetKey); ok && spent >= b.USD.Micro() {
			p.m.BudgetRejects.WithLabelValues(p.FeatureLabel(x.Feature), "budget").Inc()
			return &proxy.Rejection{Status: http.StatusTooManyRequests, Type: "rate_limit_error",
				Message: "Tokengate budget for feature " + x.Feature + " is used up for this " + b.Per}
		}
	}

	e.RouterFeatures = router.Features(x.Req)
	active := pol.Route.Mode != policy.ModePassthrough && p.status(x.Feature, pol.Route.Status) == policy.StatusActive
	if active {
		p.route(x, pol)
	}
	p.sample(x, pol, s, active)

	if pol.PromptCache == "auto" {
		if c, ok := p.models[x.Out.Model]; ok && c.PromptCache && promptcache.Inject(x.Out, c.MinCacheTokens) {
			p.m.CacheInjections.WithLabelValues(p.FeatureLabel(x.Feature)).Inc()
		}
	}
	e.PrefixHash = promptcache.PrefixHash(x.Out)
	// Only configured features are tracked: clients choose feature names, and one map entry
	// per made-up name would grow without bound.
	if label := p.FeatureLabel(x.Feature); p.policies != nil && label != "other" {
		if prev, loaded := p.lastPrefix.Swap(label, e.PrefixHash); loaded && prev != e.PrefixHash {
			p.m.PrefixChanges.WithLabelValues(label).Inc()
		}
	}

	// The exact-match key covers the whole client request plus who asked, so tenants and
	// features never share entries (invariant 4: only opted-in features look it up).
	e.RequestHash = x.Req.Hash(x.Req.Keys(), x.Identity.Tenant, x.Feature)
	if pol.ResponseCache.Enabled && p.state != nil {
		s.cacheKey = "tg:rc:" + x.Out.Model + ":" + e.RequestHash // entries are per served model
		e.ResponseCache = events.CacheMiss
	}
	return nil
}

// target is the model a route sends a request to.
func (p *Pipeline) target(x *proxy.Exchange, r policy.Route) string {
	if r.Mode == policy.ModeRules {
		return r.Model
	}
	m := p.router.Current()
	if m == nil {
		return r.Candidates[len(r.Candidates)-1] // no trained model yet: the strongest candidate
	}
	choice, _ := m.Choose(r.Candidates, x.Event.RouterFeatures, r.Threshold)
	return choice
}

// route rewrites the model and effort for an active route. Candidate and rolled-back
// routes leave traffic on the requested model.
func (p *Pipeline) route(x *proxy.Exchange, pol *policy.Feature) {
	r := pol.Route
	x.Out.SetModel(p.target(x, r))
	x.Event.RouteReason = events.RouteRules
	if r.Mode == policy.ModeLearned {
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
	p.m.Escalations.WithLabelValues(p.FeatureLabel(x.Feature), p.ModelLabel(x.Out.Model), reason).Inc()
	s.escalated = true
	x.Out.SetModel(target)
	if x.Event.Effort != "" {
		// The route lowered the effort for the cheap model. The stronger model gets the
		// client's own output_config back, or the escalation would answer at low effort.
		restoreOutputConfig(x.Out, x.Req)
		x.Event.Effort = ""
	}
	return true
}

// restoreOutputConfig gives out the output_config the client sent, or none if it sent none.
func restoreOutputConfig(out, orig *message.Request) {
	if raw := orig.Raw("output_config"); len(raw) > 0 {
		out.SetRaw("output_config", raw)
		return
	}
	out.Delete("output_config")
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
	// Any estimated attempt (e.g. local before an escalation) makes the total an estimate.
	e.CostEstimate = e.CostEstimate || (ok && t.Estimate(model))
	if base, ok := t.Baseline(e.Baseline, u); ok {
		e.BaselineUSD = base
	} else {
		e.BaselineUSD = cost
	}
}

// sample decides whether a routed request goes to the shadow judge. Active routes are
// compared against the baseline model; candidate routes are evaluated on the model they
// would use, while the client still gets the baseline answer.
func (p *Pipeline) sample(x *proxy.Exchange, pol *policy.Feature, s *reqState, active bool) {
	if p.samples == nil || pol.ShadowSampleRate <= 0 || pol.Route.Mode == policy.ModePassthrough {
		return
	}
	if p.rand() >= pol.ShadowSampleRate {
		return
	}
	smp := &events.ShadowSample{
		SchemaVersion: events.SchemaVersion, RequestID: x.Event.RequestID,
		Tenant: x.Event.Tenant, Feature: x.Feature,
	}
	if active {
		smp.Mode, smp.ReplayModel = events.ShadowActive, x.Event.Baseline
	} else {
		smp.Mode, smp.ReplayModel, smp.ReplayEffort = events.ShadowCandidate, p.target(x, pol.Route), pol.Route.Effort
		if r := pol.Route; r.Mode == policy.ModeLearned {
			// Exploration: a learned route that is not serving yet replays on a random
			// cheaper candidate, so the judge labels every candidate for training.
			cheaper := r.Candidates[:len(r.Candidates)-1]
			smp.ReplayModel = cheaper[int(p.rand()*float64(len(cheaper)))%len(cheaper)]
		}
	}
	s.shadow = smp
	x.CollectText = true
}

// publishSample sends the pending shadow sample of a successful, uncached request.
func (p *Pipeline) publishSample(x *proxy.Exchange, smp *events.ShadowSample) {
	e := x.Event
	if e.Status != events.StatusOK || e.ResponseCache == events.CacheHit || x.Result.Text == "" {
		return
	}
	smp.ServedModel, smp.ServedEffort = x.Out.Model, e.Effort
	if smp.ServedModel == smp.ReplayModel && smp.ReplayEffort == "" {
		return // nothing to compare, e.g. an escalation already landed on the baseline
	}
	body, err := x.Req.Body()
	if err != nil {
		return
	}
	smp.EventTime, smp.Request = e.EventTime, body
	smp.Answer, smp.StopReason = x.Result.Text, x.Result.StopReason
	p.samples.Publish(events.ShadowTopic, smp.RequestID, smp)
	e.ShadowSampled = true
	p.m.ShadowSamples.WithLabelValues(p.FeatureLabel(x.Feature)).Inc()
}

// Finish charges the request to its feature's budget and publishes its shadow sample.
func (p *Pipeline) Finish(x *proxy.Exchange) {
	s := st(x)
	if s.budgetKey != "" && x.Event.CostUSD > 0 {
		p.state.IncrByAsync(s.budgetKey, x.Event.CostUSD.Micro(), s.budgetTTL)
	}
	if s.shadow != nil {
		p.publishSample(x, s.shadow)
	}
}

// FeatureLabel bounds metric cardinality to configured features. Without a policy file no
// feature is configured, so everything but "default" is reported as "other".
func (p *Pipeline) FeatureLabel(f string) string {
	if f == "default" || (p.policies != nil && p.policies.Current().Known(f)) {
		return f
	}
	return "other"
}

// ModelLabel bounds metric cardinality to models in the capability table: clients choose
// the model name, and the upstream may happily answer or reject any string.
func (p *Pipeline) ModelLabel(model string) string {
	if _, ok := p.models[model]; ok {
		return model
	}
	return "other"
}

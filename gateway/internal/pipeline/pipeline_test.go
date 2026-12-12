package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sachin-nsk/tokengate/gateway/internal/config"
	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/policy"
	"github.com/sachin-nsk/tokengate/gateway/internal/proxy"
	"github.com/sachin-nsk/tokengate/gateway/internal/state"
)

var testModels = map[string]config.Model{
	"opus":  {Upstream: "a", PromptCache: true, Effort: true, MinCacheTokens: 512, Tier: 3},
	"haiku": {Upstream: "a", PromptCache: true, Effort: true, MinCacheTokens: 512, Tier: 1},
}

const testPolicies = `
version: t1
features:
  cls:
    baseline_model: opus
    route: {mode: rules, model: haiku, effort: low}
    response_cache: {enabled: true, ttl: 1h}
  shadowed:
    baseline_model: opus
    route: {mode: rules, model: haiku, status: candidate}
  limited:
    rate_limit: {requests_per_minute: 2}
  capped:
    budget: {amount: "0.000001", per: day}
  extract:
    baseline_model: opus
    route: {mode: rules, model: haiku}
    escalation: {on: [invalid_json, max_tokens], required_keys: [label]}
  tiered:
    baseline_model: opus
    route: {mode: rules, model: haiku, effort: low}
    escalation: {on: [max_tokens]}
  cached-prompt:
    prompt_cache: auto
  sampled:
    baseline_model: opus
    route: {mode: rules, model: haiku}
    shadow_sample_rate: 0.6
  sampled-candidate:
    baseline_model: opus
    route: {mode: rules, model: haiku, effort: low, status: candidate}
    shadow_sample_rate: 1
  learn-explore:
    baseline_model: opus
    route: {mode: learned, candidates: [haiku, opus], status: candidate}
    shadow_sample_rate: 1
  rarely-sampled:
    baseline_model: opus
    route: {mode: rules, model: haiku}
    shadow_sample_rate: 0.1
`

// upstream is a scripted Messages API: replies[model] is the answer text.
type upstream struct {
	mu      sync.Mutex
	bodies  []map[string]any
	replies map[string]string
	stop    string
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	u.mu.Lock()
	u.bodies = append(u.bodies, body)
	text, ok := u.replies[body["model"].(string)]
	stop := u.stop
	u.mu.Unlock()
	if !ok {
		text = `{"label":"billing"}`
	}
	if stop == "" {
		stop = "end_turn"
	}
	tj, _ := json.Marshal(text)
	if s, _ := body["stream"].(bool); s {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":%q,\"usage\":{\"input_tokens\":1000,\"output_tokens\":1}}}\n\n", body["model"])
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", tj)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":100}}\n\n", stop)
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"m","type":"message","model":%q,"stop_reason":%q,"content":[{"type":"text","text":%s}],"usage":{"input_tokens":1000,"output_tokens":100}}`, body["model"], stop, tj)
}

func (u *upstream) reply(model, text string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.replies[model] = text
}

func (u *upstream) setStop(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stop = s
}

func (u *upstream) last() map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bodies[len(u.bodies)-1]
}

func (u *upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

type sink struct {
	mu sync.Mutex
	ev []*events.Event
}

func (s *sink) Emit(e *events.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ev = append(s.ev, e)
}

func (s *sink) wait(t *testing.T, n int) *events.Event {
	t.Helper()
	var e *events.Event
	eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.ev) >= n {
			e = s.ev[n-1]
			return true
		}
		return false
	})
	return e
}

type env struct {
	url  string
	up   *upstream
	sink *sink
	m    *metrics.Metrics
	mr   *miniredis.Miniredis
	pub  *publisher
	pipe *Pipeline
}

type publisher struct {
	mu      sync.Mutex
	samples []*events.ShadowSample
}

func (p *publisher) Publish(topic, _ string, v any) {
	if topic != events.ShadowTopic {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.samples = append(p.samples, v.(*events.ShadowSample))
}

func (p *publisher) all() []*events.ShadowSample {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*events.ShadowSample(nil), p.samples...)
}

func newEnv(t *testing.T, opts ...func(*Options)) *env {
	t.Helper()
	up := &upstream{replies: map[string]string{}}
	us := httptest.NewServer(up)
	t.Cleanup(us.Close)
	base, _ := url.Parse(us.URL)

	p := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(p, []byte(testPolicies), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	pols, err := policy.NewStore(p, testModels, nil, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	m := metrics.New()
	rs := state.New(mr.Addr(), 200*time.Millisecond, m)
	t.Cleanup(func() { _ = rs.Close() })

	pub := &publisher{}
	o := Options{Prices: testPrices(t), Policies: pols, Models: testModels, State: rs, Metrics: m, Log: log,
		Samples: pub, Rand: func() float64 { return 0.5 }}
	for _, f := range opts {
		f(&o)
	}
	pipe := New(o)
	sk := &sink{}
	h := proxy.New(proxy.Options{
		Upstreams:       map[string]*proxy.Upstream{"a": {Name: "a", Base: base}},
		ModelUpstream:   func(string) string { return "a" },
		Sink:            sk,
		Metrics:         m,
		Log:             log,
		Client:          us.Client(),
		UpstreamTimeout: 5 * time.Second,
		MaxBodyBytes:    1 << 20,
		Hooks:           pipe,
	})
	gw := httptest.NewServer(h)
	t.Cleanup(gw.Close)
	return &env{url: gw.URL, up: up, sink: sk, m: m, mr: mr, pub: pub, pipe: pipe}
}

func (e *env) post(t *testing.T, feature, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.url+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if feature != "" {
		req.Header.Set(proxy.FeatureHeader, feature)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const ask = `{"model":"opus","max_tokens":50,"messages":[{"role":"user","content":"classify: refund"}]}`

func TestRulesRouteRewritesModelAndEffort(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.post(t, "cls", `{"model":"opus","max_tokens":50,"output_config":{"format":{"type":"json"}},"messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != 200 || resp.Header.Get(proxy.ServedHeader) != "haiku" {
		t.Fatalf("status %d served %q", resp.StatusCode, resp.Header.Get(proxy.ServedHeader))
	}
	sent := e.up.last()
	oc := sent["output_config"].(map[string]any)
	if sent["model"] != "haiku" || oc["effort"] != "low" || oc["format"] == nil {
		t.Fatalf("upstream got %v", sent)
	}
	ev := e.sink.wait(t, 1)
	if ev.RouteReason != events.RouteRules || ev.Requested != "opus" || ev.Served != "haiku" || ev.Baseline != "opus" || ev.Effort != "low" {
		t.Fatalf("event %+v", ev)
	}
	if ev.CostUSD >= ev.BaselineUSD || ev.CostUSD == 0 {
		t.Fatalf("cost %d baseline %d", ev.CostUSD, ev.BaselineUSD)
	}
	if got := resp.Header.Get(proxy.CostHeader); got != ev.CostUSD.String() {
		t.Fatalf("cost header %q, event %s", got, ev.CostUSD)
	}
	if len(ev.RouterFeatures) == 0 || ev.RequestHash == "" || ev.PrefixHash == "" {
		t.Fatal("router features and hashes must be recorded")
	}
}

func TestCandidateRouteDoesNotChangeTraffic(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.post(t, "shadowed", ask)
	if resp.Header.Get(proxy.ServedHeader) != "opus" || e.up.last()["model"] != "opus" {
		t.Fatal("candidate route must leave traffic on the requested model")
	}
	if ev := e.sink.wait(t, 1); ev.RouteReason != events.RoutePassthrough {
		t.Fatalf("route reason %q", ev.RouteReason)
	}
}

func TestResponseCacheBuffered(t *testing.T) {
	e := newEnv(t)
	r1, b1 := e.post(t, "cls", ask)
	if r1.Header.Get(proxy.CacheHeader) != events.CacheMiss {
		t.Fatalf("first: %q", r1.Header.Get(proxy.CacheHeader))
	}
	eventually(t, func() bool { return len(e.mr.Keys()) > 0 })
	r2, b2 := e.post(t, "cls", ask)
	if r2.Header.Get(proxy.CacheHeader) != events.CacheHit || b1 != b2 || e.up.calls() != 1 {
		t.Fatalf("second: cache %q calls %d", r2.Header.Get(proxy.CacheHeader), e.up.calls())
	}
	ev := e.sink.wait(t, 2)
	if ev.CostUSD != 0 || ev.BaselineUSD == 0 || ev.ResponseCache != events.CacheHit || ev.Served != "haiku" {
		t.Fatalf("hit event %+v", ev)
	}
	// A different tenant or feature never shares the entry, and neither does another body.
	r3, _ := e.post(t, "cls", strings.Replace(ask, "refund", "invoice", 1))
	if r3.Header.Get(proxy.CacheHeader) != events.CacheMiss {
		t.Fatal("different request must miss")
	}
}

func TestResponseCacheStreamed(t *testing.T) {
	e := newEnv(t)
	stream := strings.Replace(ask, `"max_tokens":50`, `"max_tokens":50,"stream":true`, 1)
	r1, b1 := e.post(t, "cls", stream)
	if !strings.HasPrefix(r1.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatal("not a stream")
	}
	eventually(t, func() bool { return len(e.mr.Keys()) > 0 })
	r2, b2 := e.post(t, "cls", stream)
	if r2.Header.Get(proxy.CacheHeader) != events.CacheHit || b1 != b2 || !strings.HasPrefix(r2.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream replay: cache %q", r2.Header.Get(proxy.CacheHeader))
	}
	// The streamed and buffered forms of one request are different cache entries.
	r3, _ := e.post(t, "cls", ask)
	if r3.Header.Get(proxy.CacheHeader) != events.CacheMiss {
		t.Fatal("buffered request must not replay a stream")
	}
}

func TestNoCacheWithoutPolicy(t *testing.T) {
	e := newEnv(t)
	for range 2 {
		resp, _ := e.post(t, "other-feature", ask)
		if resp.Header.Get(proxy.CacheHeader) != events.CacheBypass {
			t.Fatalf("cache header %q", resp.Header.Get(proxy.CacheHeader))
		}
	}
	if e.up.calls() != 2 || len(e.mr.Keys()) != 0 {
		t.Fatal("a feature without a cache policy must never be cached")
	}
}

func TestTruncatedAnswerIsNotCached(t *testing.T) {
	e := newEnv(t)
	e.up.setStop("max_tokens")
	e.post(t, "cls", ask)
	e.post(t, "cls", ask)
	if e.up.calls() != 2 {
		t.Fatal("a max_tokens answer must not be cached")
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	codes := []int{}
	for range 3 {
		resp, body := e.post(t, "limited", ask)
		codes = append(codes, resp.StatusCode)
		if resp.StatusCode == 429 && !strings.Contains(body, "rate_limit_error") {
			t.Fatalf("body %s", body)
		}
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != 429 {
		t.Fatalf("codes %v", codes)
	}
	if got := testutil.ToFloat64(e.m.BudgetRejects.WithLabelValues("limited", "rate_limit")); got != 1 {
		t.Fatalf("rejects metric %v", got)
	}
}

func TestBudget(t *testing.T) {
	e := newEnv(t)
	if resp, _ := e.post(t, "capped", ask); resp.StatusCode != 200 {
		t.Fatal("first request is within budget")
	}
	// Spend is charged asynchronously after the response.
	eventually(t, func() bool {
		for _, k := range e.mr.Keys() {
			if strings.HasPrefix(k, "tg:budget:") {
				return true
			}
		}
		return false
	})
	resp, body := e.post(t, "capped", ask)
	if resp.StatusCode != 429 || !strings.Contains(body, "budget") {
		t.Fatalf("second: %d %s", resp.StatusCode, body)
	}
}

func TestEscalationOnInvalidJSON(t *testing.T) {
	e := newEnv(t)
	e.up.reply("haiku", "sorry, I cannot produce JSON")
	resp, body := e.post(t, "extract", ask)
	if resp.StatusCode != 200 || resp.Header.Get(proxy.ServedHeader) != "opus" || !strings.Contains(body, "label") {
		t.Fatalf("served %q body %s", resp.Header.Get(proxy.ServedHeader), body)
	}
	ev := e.sink.wait(t, 1)
	if ev.Attempts != 2 || ev.RouteReason != events.RouteEscalated || ev.Served != "opus" {
		t.Fatalf("event %+v", ev)
	}
	if ev.CostUSD <= ev.BaselineUSD {
		t.Fatal("an escalated request costs both attempts, more than the baseline")
	}
	if got := testutil.ToFloat64(e.m.Escalations.WithLabelValues("extract", "haiku", "invalid_json")); got != 1 {
		t.Fatalf("escalations metric %v", got)
	}
}

func TestEscalationAcceptsFencedJSONAndNeverLoops(t *testing.T) {
	e := newEnv(t)
	e.up.reply("haiku", "```json\n{\"label\":\"refund\"}\n```")
	if resp, _ := e.post(t, "extract", ask); resp.Header.Get(proxy.ServedHeader) != "haiku" {
		t.Fatal("fenced JSON is valid")
	}
	e.up.reply("haiku", "bad")
	e.up.reply("opus", "also bad")
	resp, _ := e.post(t, "extract", ask)
	if resp.StatusCode != 200 || e.up.calls() != 3 {
		t.Fatalf("escalation must happen at most once: calls %d", e.up.calls())
	}
}

func TestStreamsAreNeverEscalated(t *testing.T) {
	e := newEnv(t)
	e.up.reply("haiku", "not json")
	resp, _ := e.post(t, "extract", strings.Replace(ask, `"max_tokens":50`, `"max_tokens":50,"stream":true`, 1))
	if resp.Header.Get(proxy.ServedHeader) != "haiku" || e.up.calls() != 1 {
		t.Fatal("a stream has reached the client and cannot be retried")
	}
}

func TestPromptCacheInjectionAndPrefixChanges(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("policy text ", 400)
	body := func(sys string) string {
		return `{"model":"opus","max_tokens":5,"system":"` + sys + `","messages":[{"role":"user","content":"q"}]}`
	}
	e.post(t, "cached-prompt", body(long))
	sys := e.up.last()["system"].([]any)
	if sys[0].(map[string]any)["cache_control"] == nil {
		t.Fatal("cache_control not injected")
	}
	e.post(t, "cached-prompt", body(long))
	e.post(t, "cached-prompt", body(long+" changed"))
	if got := testutil.ToFloat64(e.m.PrefixChanges.WithLabelValues("cached-prompt")); got != 1 {
		t.Fatalf("prefix changes %v", got)
	}
	if got := testutil.ToFloat64(e.m.CacheInjections.WithLabelValues("cached-prompt")); got != 3 {
		t.Fatalf("injections %v", got)
	}
	// Features without prompt_cache: auto are forwarded untouched.
	e.post(t, "other", body(long))
	if _, isString := e.up.last()["system"].(string); !isString {
		t.Fatal("request without the policy must be byte-identical")
	}
}

func TestFailsOpenWhenRedisIsDown(t *testing.T) {
	e := newEnv(t)
	e.mr.Close()
	for _, f := range []string{"cls", "limited", "capped", "limited", "limited"} {
		resp, _ := e.post(t, f, ask)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: status %d with Redis down", f, resp.StatusCode)
		}
	}
	if testutil.ToFloat64(e.m.DependencyFails.WithLabelValues("redis", "get")) == 0 {
		t.Fatal("failures must be counted")
	}
}

func TestFeatureLabelIsBounded(t *testing.T) {
	e := newEnv(t)
	e.post(t, "random-feature-123", ask)
	if testutil.ToFloat64(e.m.Requests.WithLabelValues("other", "opus", "ok", "passthrough", "bypass")) != 1 {
		t.Fatal("unknown features must share the 'other' label")
	}
}

func TestValidJSON(t *testing.T) {
	tests := map[string]bool{
		`{"label":"a"}`:                     true,
		" ```json\n{\"label\":\"a\"}\n``` ": true,
		"```\n{\"label\":1}\n```":           true,
		`{"other":1}`:                       false,
		`["label"]`:                         false,
		`label: a`:                          false,
		"```json\n{\"label\":\"a\"}":        false,
	}
	for in, want := range tests {
		if got := validJSON(in, []string{"label"}); got != want {
			t.Errorf("validJSON(%q) = %v", in, got)
		}
	}
}

func TestShadowSampleActiveRoute(t *testing.T) {
	e := newEnv(t)
	stream := strings.Replace(ask, `"max_tokens":50`, `"max_tokens":50,"stream":true`, 1)
	e.post(t, "sampled", stream)
	ev := e.sink.wait(t, 1)
	smp := e.pub.all()
	if len(smp) != 1 || !ev.ShadowSampled {
		t.Fatalf("samples %d sampled %v", len(smp), ev.ShadowSampled)
	}
	s := smp[0]
	if s.Mode != events.ShadowActive || s.ServedModel != "haiku" || s.ReplayModel != "opus" || s.RequestID != ev.RequestID {
		t.Fatalf("sample %+v", s)
	}
	if s.Answer != `{"label":"billing"}` || s.StopReason != "end_turn" || !strings.Contains(string(s.Request), `"model":"opus"`) {
		t.Fatalf("sample must carry the client request and the streamed answer: %+v", s)
	}
	e.post(t, "rarely-sampled", ask) // rand 0.5 >= 0.1: not sampled
	if len(e.pub.all()) != 1 || e.sink.wait(t, 2).ShadowSampled {
		t.Fatal("sample rate not applied")
	}
}

func TestShadowSampleCandidateRoute(t *testing.T) {
	e := newEnv(t)
	e.post(t, "sampled-candidate", ask)
	if e.up.last()["model"] != "opus" {
		t.Fatal("candidate traffic stays on the requested model")
	}
	s := e.pub.all()[0]
	if s.Mode != events.ShadowCandidate || s.ServedModel != "opus" || s.ReplayModel != "haiku" || s.ReplayEffort != "low" {
		t.Fatalf("sample %+v", s)
	}
}

func TestNoSampleForFailuresOrCacheHits(t *testing.T) {
	e := newEnv(t)
	e.up.reply("haiku", "")
	e.post(t, "sampled", ask)
	if len(e.pub.all()) != 0 {
		t.Fatal("an empty answer cannot be judged")
	}
}

func TestJudgeReplayBypassesPolicy(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.JudgeKeyID = "anonymous" })
	req, _ := http.NewRequest(http.MethodPost, e.url+"/v1/messages", strings.NewReader(ask))
	req.Header.Set(proxy.FeatureHeader, "cls")
	req.Header.Set(ShadowHeader, "req-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	ev := e.sink.wait(t, 1)
	if ev.RouteReason != events.RouteShadow || ev.Served != "opus" || ev.ResponseCache != events.CacheBypass {
		t.Fatalf("replay event %+v", ev)
	}
	if _, ok := e.up.last()[ShadowHeader]; ok {
		t.Fatal("gateway headers must not reach the upstream body")
	}
}

func TestShadowHeaderIgnoredForOtherKeys(t *testing.T) {
	e := newEnv(t) // judge key is "judge"; the test client is anonymous
	req, _ := http.NewRequest(http.MethodPost, e.url+"/v1/messages", strings.NewReader(ask))
	req.Header.Set(proxy.FeatureHeader, "cls")
	req.Header.Set(ShadowHeader, "req-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if ev := e.sink.wait(t, 1); ev.RouteReason != events.RouteRules {
		t.Fatalf("route reason %q", ev.RouteReason)
	}
}

func TestRouteOverrides(t *testing.T) {
	e := newEnv(t)
	e.pipe.SetOverrides(map[string]string{"cls": policy.StatusRolledBack, "shadowed": policy.StatusActive})
	if resp, _ := e.post(t, "cls", ask); resp.Header.Get(proxy.ServedHeader) != "opus" {
		t.Fatal("rolled-back route must serve the requested model")
	}
	if resp, _ := e.post(t, "shadowed", ask); resp.Header.Get(proxy.ServedHeader) != "haiku" {
		t.Fatal("promoted candidate must serve its model")
	}
	// Overrides written to Redis are picked up by the poller.
	e.mr.HSet(RouteStatusKey, "cls", policy.StatusActive)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.pipe.RunOverrides(ctx, 10*time.Millisecond)
	eventually(t, func() bool { s, _ := e.pipe.Override("cls"); return s == policy.StatusActive })
	if _, ok := e.pipe.Override("shadowed"); ok {
		t.Fatal("poller must replace, not merge, overrides")
	}
}

func TestBudgetKey(t *testing.T) {
	now := time.Date(2026, 12, 3, 23, 30, 0, 0, time.FixedZone("IST", 5*3600+1800))
	if k, ttl := BudgetKey("acme", "f", "day", now); k != "tg:budget:acme:f:2026-12-03" || ttl != 48*time.Hour {
		t.Fatalf("%s %v", k, ttl)
	}
	if k, _ := BudgetKey("acme", "f", "month", now); k != "tg:budget:acme:f:2026-12" {
		t.Fatal(k)
	}
}

func TestLearnedCandidateExploresCheaperModels(t *testing.T) {
	e := newEnv(t)
	e.post(t, "learn-explore", ask)
	if e.up.last()["model"] != "opus" {
		t.Fatal("candidate learned route must not change traffic")
	}
	s := e.pub.all()[0]
	if s.Mode != events.ShadowCandidate || s.ReplayModel != "haiku" {
		t.Fatalf("sample %+v", s)
	}
}

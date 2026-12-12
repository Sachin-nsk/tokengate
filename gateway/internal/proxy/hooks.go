package proxy

import (
	"context"
	"io"
	"net/http"

	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

// Rejection stops a request before it reaches the upstream.
type Rejection struct {
	Status  int
	Type    string // Anthropic error type, e.g. rate_limit_error
	Message string
}

// Cached is a stored response that can be replayed to the client.
type Cached struct {
	Header     http.Header
	Body       []byte
	Model      string
	StopReason string
	Usage      usage.Usage
}

// StreamRecorder captures a streamed response for the response cache. Commit is called
// only when the stream completed and reached the client.
type StreamRecorder interface {
	io.Writer
	Commit(res usage.Result)
}

// Hooks extend the passthrough proxy with policy, caching, routing and costing. Every
// hook must fail open: a broken dependency degrades a feature, never the request.
type Hooks interface {
	// Admit runs after the request is parsed. It may rewrite x.Out (model, effort,
	// cache_control) and set event fields, or reject the request.
	Admit(ctx context.Context, x *Exchange) *Rejection
	// Lookup returns a cached response for x, if the feature allows caching.
	Lookup(ctx context.Context, x *Exchange) (*Cached, bool)
	// Escalate inspects a buffered response. To retry, it rewrites x.Out (for example to a
	// stronger model) and returns true; returning false accepts the response.
	Escalate(ctx context.Context, x *Exchange, status int, res usage.Result) bool
	// Store offers a buffered response to the response cache.
	Store(ctx context.Context, x *Exchange, resp *http.Response, raw []byte)
	// StreamRecorder returns a recorder for a streamed response, or nil.
	StreamRecorder(x *Exchange, resp *http.Response) StreamRecorder
	// Cost prices one upstream attempt and adds it to the event.
	Cost(x *Exchange, model string, u usage.Usage)
	// Finish runs once per request before the event is emitted (budget accounting).
	Finish(x *Exchange)
	// FeatureLabel maps a feature to a bounded metric label value.
	FeatureLabel(feature string) string
	// ModelLabel maps a model name to a bounded metric label value.
	ModelLabel(model string) string
}

// NopHooks is plain passthrough: no policy, no cache, no costing.
type NopHooks struct{}

// Admit accepts every request.
func (NopHooks) Admit(context.Context, *Exchange) *Rejection { return nil }

// Lookup never hits.
func (NopHooks) Lookup(context.Context, *Exchange) (*Cached, bool) { return nil, false }

// Escalate never retries.
func (NopHooks) Escalate(context.Context, *Exchange, int, usage.Result) bool { return false }

// Store does nothing.
func (NopHooks) Store(context.Context, *Exchange, *http.Response, []byte) {}

// StreamRecorder records nothing.
func (NopHooks) StreamRecorder(*Exchange, *http.Response) StreamRecorder { return nil }

// Cost does nothing.
func (NopHooks) Cost(*Exchange, string, usage.Usage) {}

// Finish does nothing.
func (NopHooks) Finish(*Exchange) {}

// FeatureLabel returns the feature unchanged.
func (NopHooks) FeatureLabel(f string) string { return f }

// ModelLabel returns the model unchanged.
func (NopHooks) ModelLabel(m string) string { return m }

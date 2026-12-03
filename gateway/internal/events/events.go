// Package events defines the per-request event (topic tokengate.llm_events.v1) and the
// sinks that ship it. Emitting never blocks a request (ADR 0004).
package events

import (
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/money"
)

// Topic is the Kafka topic for request events. A breaking schema change bumps the version.
const Topic = "tokengate.llm_events.v1"

// SchemaVersion is incremented for additive changes within the topic version.
const SchemaVersion = 1

// Values of RouteReason.
const (
	RoutePassthrough = "passthrough"
	RouteRules       = "rules"
	RouteLearned     = "learned"
	RouteEscalated   = "escalated"
	RouteShadow      = "shadow" // a replay made by the shadow judge
)

// Values of ResponseCache.
const (
	CacheHit    = "hit"
	CacheMiss   = "miss"
	CacheBypass = "bypass"
)

// Values of Status.
const (
	StatusOK            = "ok"
	StatusClientError   = "client_error"   // rejected before reaching the provider
	StatusUpstreamError = "upstream_error" // provider returned an error or was unreachable
	StatusCanceled      = "canceled"       // client went away
)

// Time formats as ClickHouse DateTime64(3) text in UTC.
type Time time.Time

// MarshalJSON writes "2006-01-02 15:04:05.000".
func (t Time) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Time(t).UTC().Format("2006-01-02 15:04:05.000") + `"`), nil
}

// Event is one row of llm_events: one client request, including any escalation retries.
// It holds hashes and metadata only, never prompt or completion text.
type Event struct {
	SchemaVersion int           `json:"schema_version"`
	EventTime     Time          `json:"event_time"`
	RequestID     string        `json:"request_id"`
	Tenant        string        `json:"tenant"`
	Feature       string        `json:"feature"`
	APIKeyID      string        `json:"api_key_id"`
	Env           string        `json:"env"`
	Upstream      string        `json:"upstream"`
	Requested     string        `json:"requested_model"`
	Served        string        `json:"served_model"`
	Baseline      string        `json:"baseline_model"`
	Effort        string        `json:"effort"`
	RouteReason   string        `json:"route_reason"`
	ResponseCache string        `json:"response_cache"`
	Stream        bool          `json:"stream"`
	Attempts      uint8         `json:"attempts"`
	InputTokens   int64         `json:"input_tokens"`
	OutputTokens  int64         `json:"output_tokens"`
	CacheRead     int64         `json:"cache_read_tokens"`
	CacheWrite    int64         `json:"cache_write_tokens"`
	TTFTMs        float64       `json:"ttft_ms"`
	TotalMs       float64       `json:"total_ms"`
	OverheadMs    float64       `json:"gateway_overhead_ms"`
	HTTPStatus    int           `json:"http_status"`
	Status        string        `json:"status"`
	StopReason    string        `json:"stop_reason"`
	ErrorType     string        `json:"error_type"`
	CostUSD       money.NanoUSD `json:"cost_usd"`
	BaselineUSD   money.NanoUSD `json:"baseline_cost_usd"`
	PriceVersion  string        `json:"price_version"`
	// CostEstimate is true when cost_usd includes a price marked as an estimate in the
	// price table (local models, ADR 0007) rather than a provider list price.
	CostEstimate  bool   `json:"cost_estimate"`
	PrefixHash    string `json:"prompt_prefix_hash"`
	RequestHash   string `json:"request_hash"`
	ShadowSampled bool   `json:"shadow_sampled"`
	// RouterFeatures are the numeric request features the learned router scores; they are
	// logged so the router can be retrained from real traffic.
	RouterFeatures []float64 `json:"router_features,omitempty"`
}

// Sink receives events. Emit must not block; implementations drop and count when full.
type Sink interface {
	Emit(e *Event)
}

// Nop discards events. It is used when no Kafka brokers are configured.
type Nop struct{}

// Emit discards e.
func (Nop) Emit(*Event) {}

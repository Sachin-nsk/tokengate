package events

import "encoding/json"

// ShadowTopic carries requests sampled for shadow evaluation (ADR 0006).
const ShadowTopic = "tokengate.shadow_samples.v1"

// Shadow sample modes.
const (
	// ShadowActive: the client got the optimised answer; the judge replays on the baseline.
	ShadowActive = "active"
	// ShadowCandidate: the client got the baseline answer; the judge replays on the
	// candidate route to decide whether it may be promoted.
	ShadowCandidate = "candidate"
)

// ShadowSample is one request for the judge. Unlike events it carries prompt and answer
// text, so the topic has short retention and the judge stores only verdicts.
type ShadowSample struct {
	SchemaVersion int             `json:"schema_version"`
	EventTime     Time            `json:"event_time"`
	RequestID     string          `json:"request_id"`
	Tenant        string          `json:"tenant"`
	Feature       string          `json:"feature"`
	Mode          string          `json:"mode"`
	ServedModel   string          `json:"served_model"`
	ReplayModel   string          `json:"replay_model"`
	ReplayEffort  string          `json:"replay_effort,omitempty"`
	ServedEffort  string          `json:"served_effort,omitempty"`
	Request       json.RawMessage `json:"request"`
	Answer        string          `json:"answer"`
	StopReason    string          `json:"stop_reason"`
}

// Publisher sends arbitrary records to a topic without blocking.
type Publisher interface {
	Publish(topic, key string, v any)
}

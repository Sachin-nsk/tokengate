// Package router scores requests for the learned router (ADR 0002): a logistic regression
// per candidate model, trained in Python and served in-process from exported JSON weights.
//
// The same request features are logged on every event (router_features), so training
// data and serving always agree on what the features are. No prompt text is kept.
package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync/atomic"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/message"
)

// FeatureNames lists the request features in order. Changing it requires retraining and
// bumping FeatureVersion.
var FeatureNames = []string{
	"log_input_bytes", "messages", "has_tools", "has_code", "hard_keywords",
	"question_marks", "log_system_bytes", "log_max_tokens", "has_images",
}

// FeatureVersion identifies FeatureNames; model files must match it.
const FeatureVersion = 1

var hardKeywords = [][]byte{
	[]byte("prove"), []byte("debug"), []byte("race condition"), []byte("optimi"), []byte("why "),
	[]byte("trade-off"), []byte("refactor"), []byte("security"), []byte("explain"),
}

// Features extracts the numeric request features. It reads only sizes and simple
// markers, so it costs microseconds.
func Features(r *message.Request) []float64 {
	msgs, system, tools := r.Raw("messages"), r.Raw("system"), r.Raw("tools")
	var nmsg []json.RawMessage
	_ = json.Unmarshal(msgs, &nmsg)
	lower := bytes.ToLower(msgs)
	hard := 0
	for _, k := range hardKeywords {
		if bytes.Contains(lower, k) {
			hard++
		}
	}
	var maxTokens float64
	_ = json.Unmarshal(r.Raw("max_tokens"), &maxTokens)
	code := bytes.Contains(msgs, []byte("```")) || bytes.Contains(msgs, []byte("func ")) || bytes.Contains(msgs, []byte("def "))
	return []float64{
		math.Log1p(float64(len(msgs) + len(system) + len(tools))),
		float64(len(nmsg)),
		b2f(len(tools) > 2),
		b2f(code),
		float64(hard),
		float64(bytes.Count(msgs, []byte("?"))),
		math.Log1p(float64(len(system))),
		math.Log1p(maxTokens),
		b2f(bytes.Contains(msgs, []byte(`"type":"image"`))),
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Model is the exported router: per candidate, P(answer as good as the baseline's).
type Model struct {
	Version        string                `json:"version"`
	FeatureVersion int                   `json:"feature_version"`
	FeatureNames   []string              `json:"feature_names"`
	Candidates     map[string]Classifier `json:"candidates"`
}

// Classifier is a standardised logistic regression.
type Classifier struct {
	Mean    []float64 `json:"mean"`
	Scale   []float64 `json:"scale"`
	Weights []float64 `json:"weights"`
	Bias    float64   `json:"bias"`
}

// Prob returns the predicted probability for features x.
func (c Classifier) Prob(x []float64) float64 {
	z := c.Bias
	for i, w := range c.Weights {
		s := c.Scale[i]
		if s == 0 {
			s = 1
		}
		z += w * (x[i] - c.Mean[i]) / s
	}
	return 1 / (1 + math.Exp(-z))
}

// Parse validates a model file.
func Parse(b []byte) (*Model, error) {
	var m Model
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.FeatureVersion != FeatureVersion || len(m.FeatureNames) != len(FeatureNames) {
		return nil, fmt.Errorf("model feature version %d does not match gateway version %d", m.FeatureVersion, FeatureVersion)
	}
	for name, c := range m.Candidates {
		n := len(FeatureNames)
		if len(c.Weights) != n || len(c.Mean) != n || len(c.Scale) != n {
			return nil, fmt.Errorf("candidate %s: expected %d weights, means and scales", name, n)
		}
	}
	return &m, nil
}

// Choose picks the first (cheapest) candidate whose predicted probability reaches the
// threshold. Candidates without a classifier are skipped; the last candidate is the
// fallback and needs no classifier. It returns the choice and its probability.
func (m *Model) Choose(candidates []string, x []float64, threshold float64) (string, float64) {
	for _, c := range candidates[:len(candidates)-1] {
		clf, ok := m.Candidates[c]
		if !ok {
			continue
		}
		if p := clf.Prob(x); p >= threshold {
			return c, p
		}
	}
	return candidates[len(candidates)-1], 1
}

// Holder serves the current model and reloads it from disk.
type Holder struct {
	path string
	cur  atomic.Pointer[Model]
	log  *slog.Logger
	mod  time.Time
}

// NewHolder loads path if it exists. A missing or invalid file leaves the router without a
// model, in which case learned routes fall back to their strongest candidate.
func NewHolder(path string, log *slog.Logger) *Holder {
	h := &Holder{path: path, log: log}
	h.load()
	return h
}

// Current returns the model, or nil.
func (h *Holder) Current() *Model {
	if h == nil {
		return nil
	}
	return h.cur.Load()
}

func (h *Holder) load() {
	if h.path == "" {
		return
	}
	st, err := os.Stat(h.path)
	if err != nil {
		return
	}
	h.mod = st.ModTime()
	b, err := os.ReadFile(h.path)
	if err != nil {
		h.log.Warn("router model unreadable", "err", err)
		return
	}
	m, err := Parse(b)
	if err != nil {
		h.log.Error("router model invalid; keeping previous", "err", err)
		return
	}
	h.cur.Store(m)
	h.log.Info("router model loaded", "version", m.Version, "candidates", len(m.Candidates))
}

// Watch reloads the model file when it changes.
func (h *Holder) Watch(stop <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if st, err := os.Stat(h.path); err == nil && !st.ModTime().Equal(h.mod) {
				h.load()
			}
		}
	}
}

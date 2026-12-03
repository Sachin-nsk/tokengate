// Package policy loads per-feature policies (deploy/policies.yaml), validates routes against
// the model capability table (ADR 0007) and hot-reloads them, keeping the last good set
// when a new file is invalid (ADR 0002).
package policy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/sachin-nsk/tokengate/gateway/internal/auth"
	"github.com/sachin-nsk/tokengate/gateway/internal/config"
	"github.com/sachin-nsk/tokengate/gateway/internal/fx"
	"github.com/sachin-nsk/tokengate/gateway/internal/money"
)

// Route modes.
const (
	ModePassthrough = "passthrough"
	ModeRules       = "rules"
	ModeLearned     = "learned"
)

// Route statuses (the promotion gate, ADR 0006).
const (
	StatusActive     = "active"      // traffic uses the route
	StatusCandidate  = "candidate"   // traffic stays on the baseline; the route is only shadow-evaluated
	StatusRolledBack = "rolled_back" // demoted automatically; behaves like candidate
)

// Valid effort levels for output_config.effort.
var efforts = map[string]bool{"": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// Escalation triggers.
const (
	TriggerMaxTokens   = "max_tokens"
	TriggerRefusal     = "refusal"
	TriggerInvalidJSON = "invalid_json"
)

// Feature is the policy for one feature.
type Feature struct {
	Name             string        `yaml:"-"`
	BaselineModel    string        `yaml:"baseline_model"` // empty: the model the client requested
	Route            Route         `yaml:"route"`
	ResponseCache    ResponseCache `yaml:"response_cache"`
	PromptCache      string        `yaml:"prompt_cache"` // auto | off
	ShadowSampleRate float64       `yaml:"shadow_sample_rate"`
	Budget           *Budget       `yaml:"budget"`
	RateLimit        *RateLimit    `yaml:"rate_limit"`
	Escalation       *Escalation   `yaml:"escalation"`
}

// Route says where requests of a feature go.
type Route struct {
	Mode   string `yaml:"mode"`
	Model  string `yaml:"model"`  // rules mode
	Effort string `yaml:"effort"` // rules mode; empty leaves the client's setting
	Status string `yaml:"status"` // active (default) | candidate | rolled_back
	// Candidates are the models a learned router may choose, cheapest first.
	Candidates []string `yaml:"candidates"`
	// Threshold is the minimum predicted probability that a cheaper candidate's answer
	// matches the baseline before the learned router uses it.
	Threshold float64 `yaml:"threshold"`
	// Gate configures automatic promotion and rollback by shadow scores.
	Gate Gate `yaml:"gate"`
}

// Gate is the shadow-evaluation promotion rule.
type Gate struct {
	MinSamples   int     `yaml:"min_samples"`
	MinWinOrTie  float64 `yaml:"min_win_or_tie"`
	WindowHours  int     `yaml:"window_hours"`
	AutoPromote  bool    `yaml:"auto_promote"`
	AutoRollback bool    `yaml:"auto_rollback"`
}

// ResponseCache configures the exact response cache.
type ResponseCache struct {
	Enabled bool          `yaml:"enabled"`
	TTL     time.Duration `yaml:"ttl"`
}

// Budget caps spend per period. Amount is converted to USD at load time (ADR 0008).
type Budget struct {
	Amount   string        `yaml:"amount"`
	Currency string        `yaml:"currency"`
	Per      string        `yaml:"per"` // day | month
	USD      money.NanoUSD `yaml:"-"`
}

// RateLimit caps requests per API key and feature.
type RateLimit struct {
	RequestsPerMinute int `yaml:"requests_per_minute"`
}

// Escalation retries a failed cheap answer on a stronger model. Non-streaming only:
// a streamed answer has already reached the client.
type Escalation struct {
	On []string `yaml:"on"`
	To string   `yaml:"to"` // empty: the baseline model
	// RequiredKeys must be present when invalid_json validation is on.
	RequiredKeys []string `yaml:"required_keys"`
}

// Has reports whether trigger is enabled.
func (e *Escalation) Has(trigger string) bool {
	if e == nil {
		return false
	}
	for _, t := range e.On {
		if t == trigger {
			return true
		}
	}
	return false
}

// Active reports whether the route should serve traffic.
func (r Route) Active() bool { return r.Mode != ModePassthrough && r.Status == StatusActive }

// Set is an immutable, validated set of policies.
type Set struct {
	Version  string
	Features map[string]*Feature
	Default  *Feature
}

// Lookup returns the policy for a feature, or the default policy.
func (s *Set) Lookup(feature string) *Feature {
	if f, ok := s.Features[feature]; ok {
		return f
	}
	return s.Default
}

// Known reports whether a feature has its own policy.
func (s *Set) Known(feature string) bool {
	_, ok := s.Features[feature]
	return ok
}

// Names returns configured feature names, sorted.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.Features))
	for n := range s.Features {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

type file struct {
	Version  string              `yaml:"version"`
	Default  *Feature            `yaml:"default"`
	Features map[string]*Feature `yaml:"features"`
}

// Parse validates policy YAML against the capability table. FX rates convert non-USD
// budgets at today's rate.
func Parse(b []byte, models map[string]config.Model, rates *fx.Table, now time.Time) (*Set, error) {
	var f file
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true) // a typo in a policy must not silently disable it
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	s := &Set{Version: f.Version, Features: map[string]*Feature{}}
	if f.Default == nil {
		f.Default = &Feature{}
	}
	if err := normalize("default", f.Default, models, rates, now); err != nil {
		return nil, err
	}
	s.Default = f.Default
	for name, ft := range f.Features {
		if !auth.ValidName(name) {
			return nil, fmt.Errorf("feature %q: invalid name", name)
		}
		if ft == nil {
			ft = &Feature{}
		}
		if err := normalize(name, ft, models, rates, now); err != nil {
			return nil, err
		}
		s.Features[name] = ft
	}
	return s, nil
}

func normalize(name string, f *Feature, models map[string]config.Model, rates *fx.Table, now time.Time) error {
	f.Name = name
	fail := func(format string, a ...any) error {
		return fmt.Errorf("feature %q: %s", name, fmt.Sprintf(format, a...))
	}
	known := func(m string) (config.Model, bool) { c, ok := models[m]; return c, ok }

	if f.BaselineModel != "" {
		if _, ok := known(f.BaselineModel); !ok {
			return fail("baseline_model %q is not in the model table", f.BaselineModel)
		}
	}
	if f.PromptCache == "" {
		f.PromptCache = "off"
	}
	if f.PromptCache != "auto" && f.PromptCache != "off" {
		return fail("prompt_cache must be auto or off")
	}
	if f.ShadowSampleRate < 0 || f.ShadowSampleRate > 1 {
		return fail("shadow_sample_rate must be in [0,1]")
	}
	if f.ResponseCache.Enabled && f.ResponseCache.TTL <= 0 {
		return fail("response_cache.ttl must be positive when enabled")
	}

	r := &f.Route
	if r.Mode == "" {
		r.Mode = ModePassthrough
	}
	if r.Status == "" {
		r.Status = StatusActive
	}
	switch r.Status {
	case StatusActive, StatusCandidate, StatusRolledBack:
	default:
		return fail("route.status must be active, candidate or rolled_back")
	}
	if !efforts[r.Effort] {
		return fail("route.effort %q is not a valid effort level", r.Effort)
	}
	// Every model a request of this feature may be served by must support what the
	// feature needs (ADR 0007): nothing is stripped silently at request time.
	var targets []string
	switch r.Mode {
	case ModePassthrough:
		if r.Model != "" || len(r.Candidates) > 0 {
			return fail("passthrough routes take no model or candidates")
		}
	case ModeRules:
		if r.Model == "" {
			return fail("rules route needs a model")
		}
		targets = []string{r.Model}
	case ModeLearned:
		if len(r.Candidates) < 2 {
			return fail("learned route needs at least two candidates")
		}
		if r.Threshold <= 0 || r.Threshold >= 1 {
			r.Threshold = 0.9
		}
		targets = r.Candidates
	default:
		return fail("route.mode must be passthrough, rules or learned")
	}
	if f.Escalation != nil {
		for _, t := range f.Escalation.On {
			if t != TriggerMaxTokens && t != TriggerRefusal && t != TriggerInvalidJSON {
				return fail("escalation trigger %q unknown", t)
			}
		}
		if f.Escalation.To != "" {
			targets = append(targets, f.Escalation.To)
		}
	}
	for _, m := range targets {
		c, ok := known(m)
		if !ok {
			return fail("route model %q is not in the model table", m)
		}
		if f.PromptCache == "auto" && !c.PromptCache {
			return fail("prompt_cache: auto but model %q does not support prompt caching", m)
		}
		if r.Effort != "" && !c.Effort {
			return fail("route.effort set but model %q does not support effort", m)
		}
	}
	g := &r.Gate
	if g.MinSamples == 0 {
		g.MinSamples = 200
	}
	if g.MinWinOrTie == 0 {
		g.MinWinOrTie = 0.95
	}
	if g.WindowHours == 0 {
		g.WindowHours = 24
	}
	if (g.AutoPromote || g.AutoRollback) && f.ShadowSampleRate == 0 {
		return fail("auto promotion or rollback needs shadow_sample_rate > 0")
	}

	if b := f.Budget; b != nil {
		if b.Per != "day" && b.Per != "month" {
			return fail("budget.per must be day or month")
		}
		cur := b.Currency
		if cur == "" {
			cur = "USD"
		}
		var err error
		if cur == "USD" {
			b.USD, err = money.Parse(b.Amount)
		} else if rates == nil {
			err = errors.New("no FX table")
		} else {
			b.USD, err = rates.ToUSD(b.Amount, cur, now)
		}
		if err != nil || b.USD <= 0 {
			return fail("budget amount %q %s: %v", b.Amount, cur, err)
		}
	}
	if rl := f.RateLimit; rl != nil && rl.RequestsPerMinute <= 0 {
		return fail("rate_limit.requests_per_minute must be positive")
	}
	return nil
}

// Store holds the current policy set and reloads it from disk.
type Store struct {
	path   string
	models map[string]config.Model
	rates  *fx.Table
	cur    atomic.Pointer[Set]
	log    *slog.Logger
	onLoad func(ok bool)

	mu   sync.Mutex // serialises reloads and guards the file stamp
	mod  time.Time
	size int64
}

// NewStore loads path once; a failure here is fatal because there is no last good set.
func NewStore(path string, models map[string]config.Model, rates *fx.Table, log *slog.Logger, onLoad func(ok bool)) (*Store, error) {
	s := &Store{path: path, models: models, rates: rates, log: log, onLoad: onLoad}
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Current returns the active policy set. It never returns nil.
func (s *Store) Current() *Set { return s.cur.Load() }

// Reload re-reads the file now. On error the current set stays in force.
func (s *Store) Reload() error {
	err := s.reload()
	if err != nil {
		s.log.Error("policy reload failed; keeping last good policies", "err", err, "version", s.Current().Version)
	}
	return err
}

func (s *Store) reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := os.Stat(s.path)
	if err != nil {
		s.report(false)
		return err
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		s.report(false)
		return err
	}
	set, err := Parse(b, s.models, s.rates, time.Now())
	if err != nil {
		s.report(false)
		return fmt.Errorf("%s: %w", s.path, err)
	}
	s.cur.Store(set)
	s.mod, s.size = st.ModTime(), st.Size()
	s.report(true)
	s.log.Info("policies loaded", "version", set.Version, "features", set.Names())
	return nil
}

func (s *Store) report(ok bool) {
	if s.onLoad != nil {
		s.onLoad(ok)
	}
}

// Watch polls the file and reloads it when it changes, until ctx is done. Polling (not
// inotify) also works with bind mounts and ConfigMap symlink swaps.
func (s *Store) Watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st, err := os.Stat(s.path)
			if err != nil {
				continue
			}
			s.mu.Lock()
			changed := !st.ModTime().Equal(s.mod) || st.Size() != s.size
			if changed {
				s.mod, s.size = st.ModTime(), st.Size() // do not retry a bad file every tick
			}
			s.mu.Unlock()
			if changed {
				_ = s.Reload()
			}
		}
	}
}

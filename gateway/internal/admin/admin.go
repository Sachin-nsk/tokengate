// Package admin serves the operator API on a separate port (spec: api/admin.openapi.yaml).
// It is used by the promotion controller and by operators; nothing on the request path
// depends on it.
package admin

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/auth"
	"github.com/sachin-nsk/tokengate/gateway/internal/money"
	"github.com/sachin-nsk/tokengate/gateway/internal/pipeline"
	"github.com/sachin-nsk/tokengate/gateway/internal/policy"
	"github.com/sachin-nsk/tokengate/gateway/internal/state"
)

// Options configure the admin API.
type Options struct {
	Token    string // bearer token; required
	Policies *policy.Store
	Pipeline *pipeline.Pipeline
	State    *state.Store
	Now      func() time.Time
}

// Handler serves the admin API.
type Handler struct {
	o   Options
	mux *http.ServeMux
}

// New returns the admin handler.
func New(o Options) *Handler {
	if o.Now == nil {
		o.Now = time.Now
	}
	h := &Handler{o: o, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /admin/v1/policies", h.getPolicies)
	h.mux.HandleFunc("POST /admin/v1/policies/reload", h.reload)
	h.mux.HandleFunc("GET /admin/v1/routes", h.getRoutes)
	h.mux.HandleFunc("PUT /admin/v1/routes/{feature}", h.putRoute)
	h.mux.HandleFunc("DELETE /admin/v1/routes/{feature}", h.deleteRoute)
	h.mux.HandleFunc("GET /admin/v1/budgets/{tenant}/{feature}", h.getBudget)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if h.o.Token == "" || !ok || subtle.ConstantTimeCompare([]byte(tok), []byte(h.o.Token)) != 1 {
		writeErr(w, http.StatusUnauthorized, "missing or wrong bearer token")
		return
	}
	h.mux.ServeHTTP(w, r)
}

// FeatureView is the public form of a feature policy.
type FeatureView struct {
	Name             string   `json:"name"`
	BaselineModel    string   `json:"baseline_model,omitempty"`
	Mode             string   `json:"mode"`
	Model            string   `json:"model,omitempty"`
	Candidates       []string `json:"candidates,omitempty"`
	Effort           string   `json:"effort,omitempty"`
	ConfiguredStatus string   `json:"configured_status"`
	Override         string   `json:"override,omitempty"`
	EffectiveStatus  string   `json:"effective_status"`
	ShadowSampleRate float64  `json:"shadow_sample_rate"`
	ResponseCache    bool     `json:"response_cache"`
	PromptCache      string   `json:"prompt_cache"`
	BudgetUSD        string   `json:"budget_usd,omitempty"`
	BudgetPer        string   `json:"budget_per,omitempty"`
	Gate             struct {
		MinSamples   int     `json:"min_samples"`
		MinWinOrTie  float64 `json:"min_win_or_tie"`
		WindowHours  int     `json:"window_hours"`
		AutoPromote  bool    `json:"auto_promote"`
		AutoRollback bool    `json:"auto_rollback"`
	} `json:"gate"`
}

func (h *Handler) view(f *policy.Feature) FeatureView {
	v := FeatureView{
		Name: f.Name, BaselineModel: f.BaselineModel, Mode: f.Route.Mode, Model: f.Route.Model,
		Candidates: f.Route.Candidates, Effort: f.Route.Effort, ConfiguredStatus: f.Route.Status,
		ShadowSampleRate: f.ShadowSampleRate, ResponseCache: f.ResponseCache.Enabled, PromptCache: f.PromptCache,
	}
	v.EffectiveStatus = v.ConfiguredStatus
	if o, ok := h.o.Pipeline.Override(f.Name); ok {
		v.Override, v.EffectiveStatus = o, o
	}
	if f.Budget != nil {
		v.BudgetUSD, v.BudgetPer = f.Budget.USD.String(), f.Budget.Per
	}
	g := f.Route.Gate
	v.Gate.MinSamples, v.Gate.MinWinOrTie, v.Gate.WindowHours = g.MinSamples, g.MinWinOrTie, g.WindowHours
	v.Gate.AutoPromote, v.Gate.AutoRollback = g.AutoPromote, g.AutoRollback
	return v
}

func (h *Handler) views() []FeatureView {
	set := h.o.Policies.Current()
	out := []FeatureView{}
	for _, n := range set.Names() {
		out = append(out, h.view(set.Features[n]))
	}
	return out
}

func (h *Handler) getPolicies(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"version": h.o.Policies.Current().Version, "features": h.views()})
}

func (h *Handler) reload(w http.ResponseWriter, _ *http.Request) {
	if err := h.o.Policies.Reload(); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": h.o.Policies.Current().Version})
}

func (h *Handler) getRoutes(w http.ResponseWriter, _ *http.Request) {
	routes := []FeatureView{}
	for _, v := range h.views() {
		if v.Mode != policy.ModePassthrough {
			routes = append(routes, v)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": routes})
}

// routeFeature returns the routed feature named in the path, or writes an error.
func (h *Handler) routeFeature(w http.ResponseWriter, r *http.Request) (*policy.Feature, bool) {
	name := r.PathValue("feature")
	set := h.o.Policies.Current()
	if !set.Known(name) {
		writeErr(w, http.StatusNotFound, "unknown feature "+name)
		return nil, false
	}
	f := set.Lookup(name)
	if f.Route.Mode == policy.ModePassthrough {
		writeErr(w, http.StatusConflict, "feature "+name+" has a passthrough route")
		return nil, false
	}
	return f, true
}

type statusChange struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (h *Handler) putRoute(w http.ResponseWriter, r *http.Request) {
	f, ok := h.routeFeature(w, r)
	if !ok {
		return
	}
	var body statusChange
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "body must be {\"status\": ..., \"reason\": ...}")
		return
	}
	switch body.Status {
	case policy.StatusActive, policy.StatusCandidate, policy.StatusRolledBack:
	default:
		writeErr(w, http.StatusBadRequest, "status must be active, candidate or rolled_back")
		return
	}
	if err := h.o.State.HSet(r.Context(), pipeline.RouteStatusKey, f.Name, body.Status); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "could not store override: "+err.Error())
		return
	}
	h.refresh(r)
	writeJSON(w, http.StatusOK, h.view(f))
}

func (h *Handler) deleteRoute(w http.ResponseWriter, r *http.Request) {
	f, ok := h.routeFeature(w, r)
	if !ok {
		return
	}
	if err := h.o.State.HDel(r.Context(), pipeline.RouteStatusKey, f.Name); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "could not remove override: "+err.Error())
		return
	}
	h.refresh(r)
	writeJSON(w, http.StatusOK, h.view(f))
}

// refresh makes this instance see an override change at once; other instances pick it
// up on their next poll.
func (h *Handler) refresh(r *http.Request) {
	if m, ok := h.o.State.HGetAll(r.Context(), pipeline.RouteStatusKey); ok {
		h.o.Pipeline.SetOverrides(m)
	}
}

func (h *Handler) getBudget(w http.ResponseWriter, r *http.Request) {
	tenant, name := r.PathValue("tenant"), r.PathValue("feature")
	if !auth.ValidName(tenant) {
		writeErr(w, http.StatusBadRequest, "invalid tenant")
		return
	}
	set := h.o.Policies.Current()
	f := set.Lookup(name)
	if !set.Known(name) || f.Budget == nil {
		writeErr(w, http.StatusNotFound, "feature "+name+" has no budget")
		return
	}
	key, _ := pipeline.BudgetKey(tenant, name, f.Budget.Per, h.o.Now())
	micro, ok := h.o.State.GetInt(r.Context(), key)
	if !ok {
		writeErr(w, http.StatusServiceUnavailable, "budget store unavailable")
		return
	}
	spent := money.NanoUSD(micro * 1000)
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant": tenant, "feature": name, "per": f.Budget.Per,
		"limit_usd": f.Budget.USD.String(), "spent_usd": spent.String(),
		"remaining_usd": max(f.Budget.USD-spent, 0).String(),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

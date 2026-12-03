package admin

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/sachin-nsk/tokengate/gateway/internal/config"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/pipeline"
	"github.com/sachin-nsk/tokengate/gateway/internal/policy"
	"github.com/sachin-nsk/tokengate/gateway/internal/pricing"
	"github.com/sachin-nsk/tokengate/gateway/internal/state"
)

const pols = `
version: a1
features:
  cls:
    baseline_model: opus
    route: {mode: rules, model: haiku, status: candidate}
    shadow_sample_rate: 0.1
    budget: {amount: "2.50", per: day}
  plain: {}
`

type fixture struct {
	srv  *httptest.Server
	mr   *miniredis.Miniredis
	pipe *pipeline.Pipeline
	path string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	models := map[string]config.Model{"opus": {Upstream: "a"}, "haiku": {Upstream: "a"}}
	p := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(p, []byte(pols), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	store, err := policy.NewStore(p, models, nil, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	m := metrics.New()
	rs := state.New(mr.Addr(), time.Second, m)
	t.Cleanup(func() { _ = rs.Close() })
	prices, err := pricing.New(pricing.File{Version: "x", Models: map[string]pricing.Entry{"opus": {Rates: pricing.Rates{Input: "4", Output: "20", CacheRead: "0.2", CacheWrite: "5"}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe := pipeline.New(pipeline.Options{Prices: prices, Policies: store, Models: models, State: rs, Metrics: m, Log: log})
	now := func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) }
	srv := httptest.NewServer(New(Options{Token: "s3cret", Policies: store, Pipeline: pipe, State: rs, Now: now}))
	t.Cleanup(srv.Close)
	return &fixture{srv: srv, mr: mr, pipe: pipe, path: p}
}

func (f *fixture) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestAuth(t *testing.T) {
	f := setup(t)
	for _, h := range []string{"", "Bearer wrong", "s3cret"} {
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/admin/v1/policies", nil)
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%q: status %d", h, resp.StatusCode)
		}
	}
}

func TestPoliciesAndRoutes(t *testing.T) {
	f := setup(t)
	code, body := f.do(t, http.MethodGet, "/admin/v1/policies", "")
	if code != 200 || body["version"] != "a1" || len(body["features"].([]any)) != 2 {
		t.Fatalf("%d %v", code, body)
	}
	_, body = f.do(t, http.MethodGet, "/admin/v1/routes", "")
	routes := body["routes"].([]any)
	if len(routes) != 1 || routes[0].(map[string]any)["effective_status"] != "candidate" {
		t.Fatalf("routes %v", routes)
	}
}

func TestPromoteAndRollback(t *testing.T) {
	f := setup(t)
	code, body := f.do(t, http.MethodPut, "/admin/v1/routes/cls", `{"status":"active","reason":"win-or-tie 0.97 over 250 samples"}`)
	if code != 200 || body["effective_status"] != "active" || body["override"] != "active" {
		t.Fatalf("%d %v", code, body)
	}
	if f.mr.HGet(pipeline.RouteStatusKey, "cls") != "active" {
		t.Fatal("override not stored")
	}
	if s, _ := f.pipe.Override("cls"); s != "active" {
		t.Fatal("override not applied locally")
	}
	code, body = f.do(t, http.MethodDelete, "/admin/v1/routes/cls", "")
	if code != 200 || body["effective_status"] != "candidate" {
		t.Fatalf("%d %v", code, body)
	}

	tests := []struct {
		path, body string
		want       int
	}{
		{"/admin/v1/routes/cls", `{"status":"maybe"}`, 400},
		{"/admin/v1/routes/cls", `nope`, 400},
		{"/admin/v1/routes/plain", `{"status":"active"}`, 409},
		{"/admin/v1/routes/unknown", `{"status":"active"}`, 404},
	}
	for _, tt := range tests {
		if code, _ := f.do(t, http.MethodPut, tt.path, tt.body); code != tt.want {
			t.Errorf("%s %s: %d, want %d", tt.path, tt.body, code, tt.want)
		}
	}
	f.mr.Close()
	if code, _ := f.do(t, http.MethodPut, "/admin/v1/routes/cls", `{"status":"active"}`); code != 503 {
		t.Fatalf("redis down: %d", code)
	}
}

func TestReload(t *testing.T) {
	f := setup(t)
	if err := os.WriteFile(f.path, []byte(strings.Replace(pols, "a1", "a2", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(t, http.MethodPost, "/admin/v1/policies/reload", ""); code != 200 || body["version"] != "a2" {
		t.Fatalf("%d %v", code, body)
	}
	if err := os.WriteFile(f.path, []byte("features: {x: {route: {mode: bad}}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.do(t, http.MethodPost, "/admin/v1/policies/reload", ""); code != 422 {
		t.Fatalf("bad file: %d", code)
	}
}

func TestBudget(t *testing.T) {
	f := setup(t)
	key, _ := pipeline.BudgetKey("acme", "cls", "day", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	if err := f.mr.Set(key, "1000000"); err != nil { // $1.00 in micro-USD
		t.Fatal(err)
	}
	code, body := f.do(t, http.MethodGet, "/admin/v1/budgets/acme/cls", "")
	if code != 200 || body["spent_usd"] != "1.000000000" || body["remaining_usd"] != "1.500000000" || body["limit_usd"] != "2.500000000" {
		t.Fatalf("%d %v", code, body)
	}
	if code, _ := f.do(t, http.MethodGet, "/admin/v1/budgets/acme/plain", ""); code != 404 {
		t.Fatalf("no budget: %d", code)
	}
}

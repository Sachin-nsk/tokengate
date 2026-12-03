package proxy

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/auth"
	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/fakeupstream"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
)

// captureSink records emitted events.
type captureSink struct {
	mu     sync.Mutex
	events []events.Event
}

func (c *captureSink) Emit(e *events.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, *e)
}

func (c *captureSink) all() []events.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]events.Event(nil), c.events...)
}

type fixture struct {
	gw   *httptest.Server
	sink *captureSink
}

func newFixture(t *testing.T, upstream http.Handler, apiKey string, keys *auth.Keys) *fixture {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	return newFixtureURL(t, up.URL, apiKey, keys)
}

func newFixtureURL(t *testing.T, upstreamURL, apiKey string, keys *auth.Keys) *fixture {
	t.Helper()
	base, _ := url.Parse(upstreamURL)
	sink := &captureSink{}
	h := New(Options{
		Upstreams:       map[string]*Upstream{"anthropic": {Name: "anthropic", Base: base, APIKey: apiKey}},
		ModelUpstream:   func(string) string { return "anthropic" },
		Keys:            keys,
		Sink:            sink,
		Metrics:         metrics.New(),
		Log:             slog.New(slog.DiscardHandler),
		Client:          &http.Client{},
		UpstreamTimeout: 5 * time.Second,
		MaxBodyBytes:    1 << 20,
		Env:             "test",
	})
	gw := httptest.NewServer(h)
	t.Cleanup(gw.Close)
	return &fixture{gw: gw, sink: sink}
}

func post(t *testing.T, url, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestNonStreamingPassthrough(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_upstream")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","model":"claude-haiku-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`)
	})
	f := newFixture(t, upstream, "sk-gateway", nil)
	body := `{"model":"claude-haiku-5-5", "max_tokens":10,"messages":[{"role":"user","content":"hi"}],"brand_new_field":{"x":1}}`
	resp := post(t, f.gw.URL+"/v1/messages?beta=true", body, map[string]string{
		"X-Api-Key": "client-key", "Anthropic-Version": "2023-06-01", FeatureHeader: "ticket-classifier",
	})
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(out), `"text":"hi"`) {
		t.Fatalf("status %d body %s", resp.StatusCode, out)
	}
	if string(gotBody) != body {
		t.Errorf("body not forwarded verbatim:\n got %s\nwant %s", gotBody, body)
	}
	if gotHeader.Get("X-Api-Key") != "sk-gateway" || gotHeader.Get("Anthropic-Version") != "2023-06-01" || gotHeader.Get(FeatureHeader) != "" {
		t.Errorf("unexpected upstream headers: %v", gotHeader)
	}
	if resp.Header.Get("Request-Id") != "req_upstream" || resp.Header.Get(RequestIDHeader) == "" || resp.Header.Get(ServedHeader) != "claude-haiku-5-5" {
		t.Errorf("unexpected response headers: %v", resp.Header)
	}
	waitFor(t, func() bool { return len(f.sink.all()) == 1 })
	e := f.sink.all()[0]
	if e.Feature != "ticket-classifier" || e.InputTokens != 11 || e.OutputTokens != 7 || e.CacheRead != 3 || e.CacheWrite != 2 ||
		e.Status != events.StatusOK || e.StopReason != "end_turn" || e.HTTPStatus != 200 || e.Tenant != "default" ||
		e.Attempts != 1 || e.RouteReason != events.RoutePassthrough || e.Env != "test" || e.RequestID != resp.Header.Get(RequestIDHeader) {
		t.Errorf("unexpected event: %+v", e)
	}
	if e.TotalMs <= 0 || e.OverheadMs < 0 || e.OverheadMs > e.TotalMs {
		t.Errorf("bad timings: total %v overhead %v", e.TotalMs, e.OverheadMs)
	}
}

func TestClientCredentialsForwardedWithoutGatewayKey(t *testing.T) {
	var got string
	f := newFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Api-Key")
		_, _ = io.WriteString(w, `{}`)
	}), "", nil)
	post(t, f.gw.URL+"/v1/messages", `{"model":"m"}`, map[string]string{"X-Api-Key": "client-key"})
	if got != "client-key" {
		t.Fatalf("x-api-key = %q", got)
	}
}

func TestStreamingIsUnbufferedAndMetered(t *testing.T) {
	release := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n")
		fl.Flush()
		<-release // the client must see the first event before the upstream finishes
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":25}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	f := newFixture(t, upstream, "", nil)
	resp := post(t, f.gw.URL+"/v1/messages", `{"model":"claude-opus-5-5","stream":true}`, nil)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	rd := bufio.NewReader(resp.Body)
	first, err := rd.ReadString('\n')
	if err != nil || first != "event: message_start\n" {
		t.Fatalf("first line %q, %v", first, err)
	}
	close(release)
	rest, _ := io.ReadAll(rd)
	if !strings.Contains(string(rest), "message_stop") {
		t.Fatalf("stream truncated: %s", rest)
	}
	waitFor(t, func() bool { return len(f.sink.all()) == 1 })
	e := f.sink.all()[0]
	if !e.Stream || e.InputTokens != 50 || e.OutputTokens != 25 || e.StopReason != "end_turn" || e.Status != events.StatusOK {
		t.Errorf("unexpected event: %+v", e)
	}
	if e.TTFTMs <= 0 {
		t.Errorf("ttft not recorded")
	}
}

func TestStreamingWithFakeUpstream(t *testing.T) {
	f := newFixture(t, fakeupstream.Handler(fakeupstream.Options{InputTokens: 9, OutputTokens: 4, ReplyText: "pong"}), "", nil)
	resp := post(t, f.gw.URL+"/v1/messages", `{"model":"claude-haiku-5-5","stream":true}`, nil)
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "pong") {
		t.Fatalf("body %s", b)
	}
	waitFor(t, func() bool { return len(f.sink.all()) == 1 })
	if e := f.sink.all()[0]; e.InputTokens != 9 || e.OutputTokens != 4 {
		t.Errorf("usage %+v", e)
	}
}

func TestRejections(t *testing.T) {
	keys, err := auth.LoadKeys(writeKeys(t, "tg-key"))
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fakeupstream.Handler(fakeupstream.Options{}), "", keys)
	ok := map[string]string{auth.Header: "tg-key"}
	tests := []struct {
		name    string
		path    string
		body    string
		headers map[string]string
		status  int
		errType string
	}{
		{"missing key", "/v1/messages", `{"model":"m"}`, nil, 401, "authentication_error"},
		{"wrong key", "/v1/messages", `{"model":"m"}`, map[string]string{auth.Header: "nope"}, 401, "authentication_error"},
		{"bad feature", "/v1/messages", `{"model":"m"}`, map[string]string{auth.Header: "tg-key", FeatureHeader: "Bad Feature"}, 400, "invalid_request_error"},
		{"no model", "/v1/messages", `{"max_tokens":1}`, ok, 400, "invalid_request_error"},
		{"too large", "/v1/messages", `{"model":"m","pad":"` + strings.Repeat("x", 2<<20) + `"}`, ok, 413, "request_too_large"},
		{"unknown path", "/v1/complete", `{}`, ok, 404, "not_found_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := post(t, f.gw.URL+tt.path, tt.body, tt.headers)
			var e struct {
				Type  string `json:"type"`
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&e)
			if resp.StatusCode != tt.status || e.Type != "error" || e.Error.Type != tt.errType {
				t.Fatalf("got %d %+v", resp.StatusCode, e)
			}
		})
	}
	if n := len(f.sink.all()); n != 0 {
		t.Errorf("rejected malformed requests emitted %d events", n)
	}
	resp := post(t, f.gw.URL+"/v1/messages", `{"model":"m"}`, ok)
	if resp.StatusCode != 200 {
		t.Fatalf("valid key: status %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return len(f.sink.all()) == 1 })
	if e := f.sink.all()[0]; e.APIKeyID != "k1" || e.Tenant != "acme" {
		t.Errorf("identity not recorded: %+v", e)
	}
}

func TestUpstreamErrorPassedThrough(t *testing.T) {
	f := newFixture(t, fakeupstream.Handler(fakeupstream.Options{ErrorRate: 1}), "", nil)
	resp := post(t, f.gw.URL+"/v1/messages", `{"model":"m"}`, nil)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 529 || !strings.Contains(string(b), "overloaded_error") {
		t.Fatalf("got %d %s", resp.StatusCode, b)
	}
	waitFor(t, func() bool { return len(f.sink.all()) == 1 })
	if e := f.sink.all()[0]; e.Status != events.StatusUpstreamError || e.ErrorType != "overloaded_error" || e.HTTPStatus != 529 {
		t.Errorf("event %+v", e)
	}
}

func TestUpstreamUnreachable(t *testing.T) {
	f := newFixtureURL(t, "http://127.0.0.1:1", "", nil) // closed port
	resp := post(t, f.gw.URL+"/v1/messages", `{"model":"m"}`, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return len(f.sink.all()) == 1 })
	if e := f.sink.all()[0]; e.Status != events.StatusUpstreamError || e.ErrorType != "upstream_unreachable" {
		t.Errorf("event %+v", e)
	}
}

func TestCountTokensForwarded(t *testing.T) {
	var path string
	f := newFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = io.WriteString(w, `{"input_tokens":12}`)
	}), "", nil)
	resp := post(t, f.gw.URL+"/v1/messages/count_tokens", `{"model":"m","messages":[]}`, nil)
	b, _ := io.ReadAll(resp.Body)
	if path != "/v1/messages/count_tokens" || string(b) != `{"input_tokens":12}` {
		t.Fatalf("path %q body %s", path, b)
	}
	if n := len(f.sink.all()); n != 0 {
		t.Errorf("count_tokens emitted %d events", n)
	}
}

func TestNewIDIsUUIDv4(t *testing.T) {
	id := newID()
	if len(id) != 36 || id[14] != '4' || !strings.ContainsAny(id[19:20], "89ab") {
		t.Fatalf("bad uuid %q", id)
	}
}

func writeKeys(t *testing.T, key string) string {
	t.Helper()
	p := t.TempDir() + "/keys.yaml"
	if err := writeFile(p, "keys:\n  - {id: k1, tenant: acme, sha256: "+auth.Hash(key)+"}\n"); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

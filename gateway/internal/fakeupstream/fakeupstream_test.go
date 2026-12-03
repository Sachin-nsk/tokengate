package fakeupstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	return rec
}

func TestNonStreaming(t *testing.T) {
	rec := post(t, Handler(Options{InputTokens: 10, OutputTokens: 5}), `{"model":"claude-haiku-5-5"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got struct {
		Model string `json:"model"`
		Usage struct {
			In  int `json:"input_tokens"`
			Out int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "claude-haiku-5-5" || got.Usage.In != 10 || got.Usage.Out != 5 {
		t.Fatalf("unexpected response %+v", got)
	}
}

func TestStreamingEventOrder(t *testing.T) {
	rec := post(t, Handler(Options{OutputTokens: 5}), `{"model":"m","stream":true}`)
	body := rec.Body.String()
	last := -1
	for _, ev := range []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"} {
		i := strings.Index(body, "event: "+ev)
		if i <= last {
			t.Fatalf("event %s missing or out of order in:\n%s", ev, body)
		}
		last = i
	}
}

func TestErrorRate(t *testing.T) {
	rec := post(t, Handler(Options{ErrorRate: 1}), `{"model":"m"}`)
	if rec.Code != 529 {
		t.Fatalf("status %d, want 529", rec.Code)
	}
}

type resp struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		In    int `json:"input_tokens"`
		Out   int `json:"output_tokens"`
		Read  int `json:"cache_read_input_tokens"`
		Write int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) resp {
	t.Helper()
	var r resp
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return r
}

func TestAutoUsageScalesWithInputAndRespectsMaxTokens(t *testing.T) {
	h := Handler(Options{})
	small := decode(t, post(t, h, `{"model":"m","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`))
	big := decode(t, post(t, h, `{"model":"m","max_tokens":1000,"messages":[{"role":"user","content":"`+strings.Repeat("x", 4000)+`"}]}`))
	if big.Usage.In < 900 || small.Usage.In > 20 {
		t.Fatalf("input tokens small=%d big=%d", small.Usage.In, big.Usage.In)
	}
	capped := decode(t, post(t, h, `{"model":"m","max_tokens":3,"messages":[{"role":"user","content":"hi"}]}`))
	if capped.Usage.Out != 3 || capped.StopReason != "max_tokens" {
		t.Fatalf("capped %+v", capped)
	}
	label := decode(t, post(t, h, `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"label: refund"}]}`))
	if label.Usage.Out > 6 || label.StopReason != "end_turn" {
		t.Fatalf("a small budget should get a short, complete answer: %+v", label)
	}
}

func TestPromptCacheSimulation(t *testing.T) {
	h := Handler(Options{})
	sys := strings.Repeat("policy text ", 400) // ~1,200 tokens
	body := func(q string) string {
		return `{"model":"claude-haiku-5-5","max_tokens":50,"system":[{"type":"text","text":"` + sys + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"` + q + `"}]}`
	}
	first := decode(t, post(t, h, body("q1")))
	second := decode(t, post(t, h, body("a different question")))
	if first.Usage.Write == 0 || first.Usage.Read != 0 {
		t.Fatalf("first request should write the cache: %+v", first.Usage)
	}
	if second.Usage.Read != first.Usage.Write || second.Usage.Write != 0 || second.Usage.In > 20 {
		t.Fatalf("second request should read the cache: %+v", second.Usage)
	}
	// Different model: caches are model scoped.
	other := decode(t, post(t, h, strings.Replace(body("q1"), "claude-haiku-5-5", "claude-opus-5-5", 1)))
	if other.Usage.Read != 0 || other.Usage.Write == 0 {
		t.Fatalf("cache leaked across models: %+v", other.Usage)
	}
	// Short prefixes are not cached.
	short := decode(t, post(t, h, `{"model":"m","system":[{"type":"text","text":"short","cache_control":{"type":"ephemeral"}}],"messages":[]}`))
	if short.Usage.Read+short.Usage.Write != 0 {
		t.Fatalf("short prefix cached: %+v", short.Usage)
	}
}

func TestSimulatedQualityDependsOnModelAndDifficulty(t *testing.T) {
	h := Handler(Options{})
	ask := func(model, content string) string {
		return decode(t, post(t, h, `{"model":"`+model+`","max_tokens":2000,"messages":[{"role":"user","content":`+content+`}]}`)).Content[0].Text
	}
	easy := `"label this ticket: refund request"`
	if ask("claude-haiku-5-5", easy) != ask("claude-opus-5-5", easy) {
		t.Error("haiku and opus should agree on an easy request")
	}
	hard, _ := json.Marshal("why does this deadlock? debug the race condition:\n```go\nfunc main() {}\n```\n" + strings.Repeat("context ", 900))
	if ask("claude-haiku-5-5", string(hard)) == ask("claude-opus-5-5", string(hard)) {
		t.Error("haiku should fail a hard request that opus answers")
	}
	first, second := ask("claude-opus-5-5", string(hard)), ask("claude-opus-5-5", string(hard))
	if first != second {
		t.Error("answers must be deterministic")
	}
}

func TestAnswersIgnoreCacheMarkers(t *testing.T) {
	h := Handler(Options{})
	sys := strings.Repeat("policy text ", 400)
	plain := `{"model":"claude-opus-5-5","max_tokens":500,"system":"` + sys + `","messages":[{"role":"user","content":"q"}]}`
	marked := `{"model":"claude-opus-5-5","max_tokens":500,"system":[{"type":"text","text":"` + sys + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"q"}]}`
	a, b := decode(t, post(t, h, plain)), decode(t, post(t, h, marked))
	if a.Content[0].Text != b.Content[0].Text || a.Usage.Out != b.Usage.Out {
		t.Fatal("a cache marker must not change the simulated answer")
	}
	if b.Usage.Write == 0 {
		t.Fatal("the marked request should still write the cache")
	}
}

func TestCountTokens(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(Options{}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hello there"}]}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "input_tokens") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestBadJSON(t *testing.T) {
	if rec := post(t, Handler(Options{}), `{`); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

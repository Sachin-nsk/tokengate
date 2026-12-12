package pipeline

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/proxy"
)

// A judge replay must go to the model it names and come back as that model's answer.
// Escalating it would replace the candidate's answer with the baseline's and score a
// weak candidate as a tie.
func TestJudgeReplayIsNeverEscalated(t *testing.T) {
	cases := []struct {
		name, stop, haikuText string
	}{
		{"max_tokens", "max_tokens", `{"label":"billing"}`},
		{"invalid_json", "", "this is not json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(o *Options) { o.JudgeKeyID = "anonymous" })
			e.up.setStop(c.stop)
			e.up.reply("haiku", c.haikuText)
			req, _ := http.NewRequest(http.MethodPost, e.url+"/v1/messages",
				strings.NewReader(`{"model":"haiku","max_tokens":50,"messages":[{"role":"user","content":"x"}]}`))
			req.Header.Set(proxy.FeatureHeader, "extract")
			req.Header.Set(ShadowHeader, "req-1")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			ev := e.sink.wait(t, 1)
			if ev.Attempts != 1 || ev.Served != "haiku" || ev.RouteReason != events.RouteShadow || e.up.calls() != 1 {
				t.Fatalf("replay was retried: attempts %d served %q reason %q upstream calls %d",
					ev.Attempts, ev.Served, ev.RouteReason, e.up.calls())
			}
			if got := resp.Header.Get(proxy.ServedHeader); got != "haiku" {
				t.Fatalf("answer came from %q", got)
			}
		})
	}
}

// The stronger model that answers an escalation runs with what the client asked for, not
// with the effort the cheap route imposed.
func TestEscalationRestoresClientEffort(t *testing.T) {
	cases := []struct {
		name, outputConfig string
		wantEffort         any // nil: the field must be absent
		wantFormat         bool
		wantOutputConfig   bool
	}{
		{"no output_config", ``, nil, false, false},
		{"client effort high", `,"output_config":{"effort":"high"}`, "high", false, true},
		{"format only", `,"output_config":{"format":{"type":"json"}}`, nil, true, true},
		{"effort and format", `,"output_config":{"effort":"medium","format":{"type":"json"}}`, "medium", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.up.setStop("max_tokens") // the cheap answer is cut off, so the route escalates
			body := `{"model":"opus","max_tokens":50` + c.outputConfig + `,"messages":[{"role":"user","content":"x"}]}`
			e.post(t, "tiered", body)
			ev := e.sink.wait(t, 1)
			if e.up.calls() != 2 || ev.Served != "opus" || ev.RouteReason != events.RouteEscalated {
				t.Fatalf("expected an escalation: calls %d served %q reason %q", e.up.calls(), ev.Served, ev.RouteReason)
			}
			sent := e.up.last()
			oc, has := sent["output_config"].(map[string]any)
			if has != c.wantOutputConfig {
				t.Fatalf("output_config present=%v, want %v: %v", has, c.wantOutputConfig, sent["output_config"])
			}
			if c.wantOutputConfig && oc["effort"] != c.wantEffort {
				t.Fatalf("effort %v, want %v", oc["effort"], c.wantEffort)
			}
			if c.wantFormat && oc["format"] == nil {
				t.Fatalf("client's other output_config fields were lost: %v", oc)
			}
			if ev.Effort != "" {
				t.Fatalf("event still records the route's effort %q for an attempt that did not use it", ev.Effort)
			}
		})
	}
}

// Anything a client can make up must not create new metric series or grow process memory.
func TestClientChosenNamesDoNotGrowState(t *testing.T) {
	e := newEnv(t)
	const n = 30
	for i := range n {
		e.post(t, fmt.Sprintf("feat-%d", i),
			fmt.Sprintf(`{"model":"junk-%d","max_tokens":5,"messages":[{"role":"user","content":"%d"}]}`, i, i))
	}
	e.post(t, "", ask) // a configured model still keeps its own label
	e.sink.wait(t, n+1)

	if got := testutil.CollectAndCount(e.m.Requests); got > 3 {
		t.Errorf("tokengate_requests_total has %d series after %d made-up models and features", got, n)
	}
	if got := testutil.CollectAndCount(e.m.Tokens); got > 12 {
		t.Errorf("tokengate_tokens_total has %d series", got)
	}
	if got := testutil.ToFloat64(e.m.Requests.WithLabelValues("default", "opus", events.StatusOK, events.RoutePassthrough, events.CacheBypass)); got != 1 {
		t.Errorf("known model lost its label: %v", got)
	}
	tracked := 0
	e.pipe.lastPrefix.Range(func(_, _ any) bool { tracked++; return true })
	if tracked > 2 {
		t.Errorf("prefix tracker holds %d entries for %d made-up features", tracked, n)
	}
}

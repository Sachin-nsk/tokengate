package promptcache

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sachin-nsk/tokengate/gateway/internal/message"
)

var long = strings.Repeat("stable policy text. ", 200) // ~4,000 bytes, ~1,000 tokens

func parse(t *testing.T, body string) *message.Request {
	t.Helper()
	r, err := message.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func body(t *testing.T, r *message.Request) map[string]any {
	t.Helper()
	b, err := r.Body()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestInjectStringSystem(t *testing.T) {
	r := parse(t, `{"model":"m","system":"`+long+`","messages":[{"role":"user","content":"q"}]}`)
	if !Inject(r, 512) {
		t.Fatal("expected injection")
	}
	sys := body(t, r)["system"].([]any)
	blk := sys[0].(map[string]any)
	if blk["text"] != long || blk["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("system %v", sys)
	}
}

func TestInjectBlockSystemMarksLastBlockAndKeepsFields(t *testing.T) {
	r := parse(t, `{"model":"m","system":[{"type":"text","text":"a"},{"type":"text","text":"`+long+`","citations":{"x":1}}],"messages":[]}`)
	if !Inject(r, 512) {
		t.Fatal("expected injection")
	}
	sys := body(t, r)["system"].([]any)
	if _, ok := sys[0].(map[string]any)["cache_control"]; ok {
		t.Error("first block must not be marked")
	}
	last := sys[1].(map[string]any)
	if last["cache_control"] == nil || last["citations"] == nil {
		t.Errorf("last block %v", last)
	}
}

func TestInjectToolsWhenNoSystem(t *testing.T) {
	r := parse(t, `{"model":"m","tools":[{"name":"a","input_schema":{}},{"name":"b","description":"`+long+`","input_schema":{}}],"messages":[]}`)
	if !Inject(r, 512) {
		t.Fatal("expected injection")
	}
	tools := body(t, r)["tools"].([]any)
	if tools[1].(map[string]any)["cache_control"] == nil || tools[0].(map[string]any)["cache_control"] != nil {
		t.Fatalf("tools %v", tools)
	}
}

func TestNoInjection(t *testing.T) {
	tests := map[string]string{
		"short prefix":        `{"model":"m","system":"short","messages":[]}`,
		"client set it":       `{"model":"m","system":[{"type":"text","text":"` + long + `","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[]}`,
		"client in messages":  `{"model":"m","system":"` + long + `","messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`,
		"top-level auto":      `{"model":"m","system":"` + long + `","cache_control":{"type":"ephemeral"},"messages":[]}`,
		"no prefix":           `{"model":"m","messages":[{"role":"user","content":"` + long + `"}]}`,
		"empty system string": `{"model":"m","system":"","tools":[],"messages":[]}`,
	}
	for name, b := range tests {
		r := parse(t, b)
		if Inject(r, 512) || r.Modified() {
			t.Errorf("%s: should not inject", name)
		}
	}
}

func TestPrefixHash(t *testing.T) {
	a := parse(t, `{"model":"m","system":"S","messages":[{"role":"user","content":"q1"}]}`)
	b := parse(t, `{"model":"m","system":"S","messages":[{"role":"user","content":"q2"}]}`)
	c := parse(t, `{"model":"m","system":"S changed","messages":[]}`)
	d := parse(t, `{"model":"other","system":"S","messages":[]}`)
	if PrefixHash(a) != PrefixHash(b) {
		t.Error("questions must not change the prefix hash")
	}
	if PrefixHash(a) == PrefixHash(c) || PrefixHash(a) == PrefixHash(d) {
		t.Error("system or model changes must change the prefix hash")
	}
}

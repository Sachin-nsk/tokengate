package message

import (
	"encoding/json"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		body    string
		model   string
		stream  bool
		wantErr bool
	}{
		{`{"model":"m","max_tokens":1,"messages":[]}`, "m", false, false},
		{`{"model":"m","stream":true}`, "m", true, false},
		{`{"model":"m","stream":null}`, "m", false, false},
		{`{"model":""}`, "", false, true},
		{`{"max_tokens":1}`, "", false, true},
		{`{"model":5}`, "", false, true},
		{`{"model":"m","stream":"yes"}`, "", false, true},
		{`[1,2]`, "", false, true},
		{`not json`, "", false, true},
	}
	for _, tt := range tests {
		r, err := Parse([]byte(tt.body))
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: err = %v", tt.body, err)
			continue
		}
		if err == nil && (r.Model != tt.model || r.Stream != tt.stream) {
			t.Errorf("%s: got model %q stream %v", tt.body, r.Model, r.Stream)
		}
	}
}

func TestUntouchedBodyIsForwardedVerbatim(t *testing.T) {
	in := []byte(`{ "model" : "m",   "zeta": 1, "alpha": {"b":2,"a":1} }`)
	r, err := Parse(in)
	if err != nil {
		t.Fatal(err)
	}
	r.SetModel("m") // same model: no change
	out, _ := r.Body()
	if string(out) != string(in) || r.Modified() {
		t.Fatalf("body changed: %s", out)
	}
}

func TestRewritePreservesUnknownFields(t *testing.T) {
	r, _ := Parse([]byte(`{"model":"big","future_field":{"x":[1,2,{"y":null}]},"max_tokens":10}`))
	r.SetModel("small")
	out, err := r.Body()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "small" || got["max_tokens"] != float64(10) || got["future_field"] == nil {
		t.Fatalf("unexpected body: %s", out)
	}
}

func TestCloneIsIndependent(t *testing.T) {
	r, _ := Parse([]byte(`{"model":"a"}`))
	c := r.Clone()
	c.SetModel("b")
	if r.Model != "a" || r.Modified() {
		t.Fatal("clone mutated original")
	}
	if b, _ := c.Body(); string(b) != `{"model":"b"}` {
		t.Fatalf("clone body %s", b)
	}
}

func TestHashIgnoresKeyOrderAndWhitespace(t *testing.T) {
	a, _ := Parse([]byte(`{"model":"m","system":{"b":1,"a":[1, 2]},"messages":[]}`))
	b, _ := Parse([]byte(`{"messages":[],"system":{ "a":[1,2],"b":1 },"model":"m"}`))
	keys := []string{"model", "system", "messages", "tools"}
	if a.Hash(keys, "t") != b.Hash(keys, "t") {
		t.Fatal("equal requests hash differently")
	}
	if a.Hash(keys, "t") == a.Hash(keys, "other-tenant") {
		t.Fatal("extra values not part of the hash")
	}
	if len(a.Hash(keys)) != 32 {
		t.Fatal("hash must be 32 hex chars")
	}
	// Large integers must not lose precision through float64.
	c, _ := Parse([]byte(`{"model":"m","seed":12345678901234567891}`))
	d, _ := Parse([]byte(`{"model":"m","seed":12345678901234567892}`))
	if c.Hash([]string{"seed"}) == d.Hash([]string{"seed"}) {
		t.Fatal("number precision lost in canonical form")
	}
}

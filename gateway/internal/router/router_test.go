package router

import (
	"encoding/json"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/sachin-nsk/tokengate/gateway/internal/message"
)

func req(t *testing.T, body string) *message.Request {
	t.Helper()
	r, err := message.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFeatures(t *testing.T) {
	easy := Features(req(t, `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"refund please"}]}`))
	hard := Features(req(t, `{"model":"m","max_tokens":2000,"system":"be careful","messages":[{"role":"user","content":"why? debug this race condition:\n`+"```"+`go\nfunc x(){}`+"```"+`"}]}`))
	if len(easy) != len(FeatureNames) {
		t.Fatalf("got %d features", len(easy))
	}
	if easy[3] != 0 || hard[3] != 1 {
		t.Error("has_code wrong")
	}
	if hard[4] != 2 || easy[4] != 0 { // "debug" and "race condition"
		t.Errorf("hard keywords easy=%v hard=%v", easy[4], hard[4])
	}
	if hard[0] <= easy[0] || hard[7] <= easy[7] || hard[6] == 0 {
		t.Error("size features not monotone")
	}
}

func model() *Model {
	n := len(FeatureNames)
	ones := make([]float64, n)
	zeros := make([]float64, n)
	for i := range ones {
		ones[i] = 1
	}
	w := make([]float64, n)
	w[3] = -10 // code makes the cheap model fail
	return &Model{
		Version: "t", FeatureVersion: FeatureVersion, FeatureNames: FeatureNames,
		Candidates: map[string]Classifier{
			"haiku":  {Mean: zeros, Scale: ones, Weights: w, Bias: 5},
			"sonnet": {Mean: zeros, Scale: ones, Weights: make([]float64, n), Bias: 3},
		},
	}
}

func TestChoose(t *testing.T) {
	m := model()
	cands := []string{"haiku", "sonnet", "opus"}
	x := make([]float64, len(FeatureNames))
	if got, p := m.Choose(cands, x, 0.9); got != "haiku" || p < 0.99 {
		t.Fatalf("easy: %s %v", got, p)
	}
	x[3] = 1 // has code: haiku p = sigmoid(-5)
	if got, _ := m.Choose(cands, x, 0.9); got != "sonnet" {
		t.Fatalf("code: %s", got)
	}
	if got, _ := m.Choose(cands, x, 0.99); got != "opus" {
		t.Fatalf("strict threshold: %s", got)
	}
	if got, _ := m.Choose([]string{"unknown", "opus"}, x, 0.5); got != "opus" {
		t.Fatalf("no classifier: %s", got)
	}
}

func TestProb(t *testing.T) {
	c := Classifier{Mean: []float64{2}, Scale: []float64{2}, Weights: []float64{1}, Bias: 0}
	if p := c.Prob([]float64{4}); math.Abs(p-1/(1+math.Exp(-1))) > 1e-12 {
		t.Fatalf("p = %v", p)
	}
}

func TestParseAndHolder(t *testing.T) {
	b, _ := json.Marshal(model())
	if _, err := Parse(b); err != nil {
		t.Fatal(err)
	}
	bad := model()
	bad.FeatureVersion = 99
	bb, _ := json.Marshal(bad)
	if _, err := Parse(bb); err == nil {
		t.Fatal("feature version mismatch accepted")
	}
	short := model()
	short.Candidates["haiku"] = Classifier{Weights: []float64{1}}
	sb, _ := json.Marshal(short)
	if _, err := Parse(sb); err == nil {
		t.Fatal("wrong weight count accepted")
	}

	p := filepath.Join(t.TempDir(), "router.json")
	h := NewHolder(p, slog.New(slog.DiscardHandler))
	if h.Current() != nil {
		t.Fatal("missing file must leave no model")
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	h.load()
	if h.Current() == nil || h.Current().Version != "t" {
		t.Fatal("model not loaded")
	}
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.load()
	if h.Current() == nil {
		t.Fatal("invalid file must keep the previous model")
	}
	var nilHolder *Holder
	if nilHolder.Current() != nil {
		t.Fatal("nil holder")
	}
}

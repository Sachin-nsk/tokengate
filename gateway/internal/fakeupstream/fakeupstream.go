// Package fakeupstream is an Anthropic Messages API mock used by CI, load tests and local
// demos. It never calls a real model.
//
// In auto mode (InputTokens or OutputTokens zero) it behaves like a provider closely
// enough to exercise every gateway lever:
//   - usage is derived from the request (about 4 bytes per token), capped by max_tokens;
//   - prompt caching is simulated: a prefix ending at the last cache_control breakpoint,
//     if at least MinCacheTokens long, is written on first use and read for 5 minutes
//     (1 hour with ttl "1h");
//   - answers are deterministic and model dependent. Each request gets a difficulty in
//     [0,1] from its shape (length, code, turns, hard keywords, plus hash noise); a model
//     answers "correctly" (the same text a strong model gives) when its capability, adjusted
//     for effort, exceeds the difficulty. Otherwise it returns a model-specific wrong answer.
//
// The quality model is a simulation for testing routing and shadow evaluation logic. It
// says nothing about real model quality.
package fakeupstream

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Options configure the mock's behaviour.
type Options struct {
	Latency        time.Duration // delay before the first byte
	TokensPerSec   float64       // output speed; 0 means instant
	InputTokens    int           // fixed usage.input_tokens; 0 derives it from the request
	OutputTokens   int           // fixed usage.output_tokens; 0 derives it from the request
	ErrorRate      float64       // fraction of requests answered with HTTP 529
	ReplyText      string        // fixed reply text; empty uses the simulated answer
	MinCacheTokens int           // shortest cacheable prefix (default 512)
}

type request struct {
	Model        string            `json:"model"`
	Stream       bool              `json:"stream"`
	MaxTokens    int               `json:"max_tokens"`
	System       json.RawMessage   `json:"system"`
	Messages     []json.RawMessage `json:"messages"`
	Tools        []json.RawMessage `json:"tools"`
	CacheControl json.RawMessage   `json:"cache_control"`
	OutputConfig struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
}

type reply struct {
	text       string
	stopReason string
	usage      map[string]any
	out        int
}

type cacheEntry struct{ expires time.Time }

type server struct {
	o     Options
	mu    sync.Mutex
	cache map[[32]byte]cacheEntry
}

// Handler returns an http.Handler serving POST /v1/messages and count_tokens.
func Handler(o Options) http.Handler {
	if o.MinCacheTokens == 0 {
		o.MinCacheTokens = 512
	}
	s := &server{o: o, cache: map[[32]byte]cacheEntry{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", s.messages)
	mux.HandleFunc("POST /v1/messages/count_tokens", func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
			return
		}
		blocks := flatten(req)
		total := 0
		for _, b := range blocks {
			total += len(b.raw)
		}
		writeJSON(w, map[string]any{"input_tokens": tokens(total)})
	})
	return mux
}

func (s *server) messages(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
		return
	}
	if !sleep(r, s.o.Latency) {
		return
	}
	if s.o.ErrorRate > 0 && rand.Float64() < s.o.ErrorRate { //nolint:gosec // test mock, not security-sensitive
		writeError(w, 529, "overloaded_error", "overloaded")
		return
	}
	rep := s.answer(req)
	if req.Stream {
		s.stream(w, r, req.Model, rep)
		return
	}
	if !sleep(r, s.genTime(rep.out)) {
		return
	}
	writeJSON(w, message(req.Model, rep, rep.text, rep.stopReason, rep.usage))
}

func (s *server) genTime(out int) time.Duration {
	if s.o.TokensPerSec <= 0 {
		return 0
	}
	return time.Duration(float64(out) / s.o.TokensPerSec * float64(time.Second))
}

// block is one renderable piece of the prompt, in cache order (tools, system, messages).
type block struct {
	raw json.RawMessage
	bp  string // "" or the cache_control ttl ("5m" or "1h") when this block is a breakpoint
	// sem is the block's content without cache markers, in one canonical form, so that
	// answers do not depend on how (or whether) a gateway marked the prompt for caching.
	sem []byte
}

func newBlock(raw json.RawMessage) block {
	return block{raw: raw, bp: breakpoint(raw), sem: semantic(raw)}
}

func semantic(raw json.RawMessage) []byte {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		raw, _ = json.Marshal(map[string]string{"type": "text", "text": s})
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	delete(obj, "cache_control")
	b, err := json.Marshal(obj) // sorted keys
	if err != nil {
		return raw
	}
	return b
}

func breakpoint(raw json.RawMessage) string {
	var v struct {
		CacheControl *struct {
			TTL string `json:"ttl"`
		} `json:"cache_control"`
	}
	if json.Unmarshal(raw, &v) != nil || v.CacheControl == nil {
		return ""
	}
	if v.CacheControl.TTL == "1h" {
		return "1h"
	}
	return "5m"
}

func flatten(req request) []block {
	var out []block
	for _, t := range req.Tools {
		out = append(out, newBlock(t))
	}
	if len(req.System) > 0 && req.System[0] == '[' {
		var sys []json.RawMessage
		_ = json.Unmarshal(req.System, &sys)
		for _, b := range sys {
			out = append(out, newBlock(b))
		}
	} else if len(req.System) > 0 {
		out = append(out, newBlock(req.System))
	}
	for _, m := range req.Messages {
		var msg struct {
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(m, &msg)
		if len(msg.Content) > 0 && msg.Content[0] == '[' {
			var parts []json.RawMessage
			_ = json.Unmarshal(msg.Content, &parts)
			for _, p := range parts {
				out = append(out, newBlock(p))
			}
		} else {
			out = append(out, block{raw: m, sem: m})
		}
	}
	// Top-level automatic caching places the breakpoint on the last block.
	if len(req.CacheControl) > 0 && string(req.CacheControl) != "null" && len(out) > 0 && out[len(out)-1].bp == "" {
		out[len(out)-1].bp = breakpoint(json.RawMessage(`{"cache_control":` + string(req.CacheControl) + `}`))
	}
	return out
}

func tokens(nbytes int) int { return max(1, (nbytes+3)/4) }

func (s *server) answer(req request) reply {
	blocks := flatten(req)
	h := sha256.New()
	total, prefixBytes, ttl := 0, 0, ""
	for _, b := range blocks {
		total += len(b.raw)
		h.Write(b.sem)
		if b.bp != "" {
			prefixBytes, ttl = total, b.bp
		}
	}
	sum := h.Sum(nil)

	// Prompt cache simulation.
	in, read, write := tokens(total), 0, 0
	if prefixBytes > 0 && tokens(prefixBytes) >= s.o.MinCacheTokens {
		var prefixKey [32]byte
		ph := sha256.New()
		ph.Write([]byte(req.Model))
		seen := 0
		for _, b := range blocks {
			if seen >= prefixBytes {
				break
			}
			ph.Write(b.raw)
			seen += len(b.raw)
		}
		copy(prefixKey[:], ph.Sum(nil))
		pt := tokens(prefixBytes)
		life := 5 * time.Minute
		if ttl == "1h" {
			life = time.Hour
		}
		now := time.Now()
		s.mu.Lock()
		if e, ok := s.cache[prefixKey]; ok && now.Before(e.expires) {
			read = pt
		} else {
			write = pt
		}
		s.cache[prefixKey] = cacheEntry{expires: now.Add(life)} // reads refresh the TTL
		s.mu.Unlock()
		in = max(1, in-pt)
	}
	if s.o.InputTokens > 0 {
		in, read, write = s.o.InputTokens, 0, 0
	}

	d := difficulty(blocks, sum)
	capability := modelCapability(req.Model) + effortDelta(req.OutputConfig.Effort)
	correct := capability > d

	out := s.o.OutputTokens
	if out == 0 {
		out = 20 + int(d*280) + int(sum[5])%20
		if req.MaxTokens >= 8 && req.MaxTokens <= 64 {
			// A small budget means a short answer was asked for (a label, a yes/no):
			// real models answer briefly instead of running into the limit.
			out = 2 + int(sum[5])%5
		}
	}
	stop := "end_turn"
	if req.MaxTokens > 0 && out > req.MaxTokens {
		out, stop = req.MaxTokens, "max_tokens"
	}

	text := s.o.ReplyText
	if text == "" {
		id := hex.EncodeToString(sum[:8])
		if correct {
			text = "answer-" + id
		} else {
			mh := sha256.Sum256([]byte(req.Model + id))
			text = "answer-" + hex.EncodeToString(mh[:8])
		}
		if out > 1 {
			text += strings.Repeat(" lorem", min(out-1, 400))
		}
	}
	return reply{
		text: text, stopReason: stop, out: out,
		usage: map[string]any{
			"input_tokens": in, "output_tokens": out,
			"cache_creation_input_tokens": write, "cache_read_input_tokens": read,
		},
	}
}

var hardWords = []string{"prove", "debug", "race condition", "optimi", "why ", "trade-off", "refactor", "security"}

// difficulty maps request shape to [0,1]. Deterministic for identical requests.
func difficulty(blocks []block, sum []byte) float64 {
	var all bytes.Buffer
	turns := 0
	for _, b := range blocks {
		all.Write(b.sem)
		if bytes.Contains(b.sem, []byte(`"role"`)) || bytes.Contains(b.sem, []byte(`"type":"text"`)) {
			turns++
		}
	}
	text := strings.ToLower(all.String())
	d := 0.1 + 0.25*math.Min(1, float64(all.Len())/8000)
	if strings.Contains(text, "```") || strings.Contains(text, "func ") || strings.Contains(text, "def ") {
		d += 0.25
	}
	d += 0.1 * math.Min(1, float64(turns)/6)
	for _, w := range hardWords {
		if strings.Contains(text, w) {
			d += 0.2
			break
		}
	}
	noise := float64(binary.BigEndian.Uint16(sum[:2]))/65535*0.2 - 0.1
	return math.Max(0, math.Min(1, d+noise))
}

func modelCapability(model string) float64 {
	switch {
	case strings.Contains(model, "haiku"):
		return 0.45
	case strings.Contains(model, "sonnet"):
		return 0.7
	case strings.Contains(model, "opus"):
		return 0.9
	case strings.Contains(model, "fable"), strings.Contains(model, "mythos"):
		return 0.97
	case strings.HasPrefix(model, "claude"):
		return 0.9
	default: // local models
		return 0.3
	}
}

func effortDelta(effort string) float64 {
	switch effort {
	case "low":
		return -0.12
	case "medium":
		return -0.05
	case "xhigh":
		return 0.02
	case "max":
		return 0.03
	}
	return 0
}

func message(model string, rep reply, text, stop any, usage map[string]any) map[string]any {
	content := []any{}
	if t, ok := text.(string); ok {
		content = append(content, map[string]any{"type": "text", "text": t})
	}
	return map[string]any{
		"id": "msg_fake_" + fmt.Sprint(rep.out), "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": stop, "stop_sequence": nil, "usage": usage,
	}
}

func (s *server) stream(w http.ResponseWriter, r *http.Request, model string, rep reply) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	f, _ := w.(http.Flusher)
	send := func(event string, data any) {
		b, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if f != nil {
			f.Flush()
		}
	}
	startUsage := map[string]any{}
	for k, v := range rep.usage {
		startUsage[k] = v
	}
	startUsage["output_tokens"] = 1
	send("message_start", map[string]any{"type": "message_start", "message": message(model, rep, nil, nil, startUsage)})
	send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	// Split the text into up to 8 deltas, spreading generation time across them.
	words := strings.SplitAfter(rep.text, " ")
	chunks := min(8, len(words))
	per := (len(words) + chunks - 1) / chunks
	pause := s.genTime(rep.out) / time.Duration(chunks)
	for i := 0; i < len(words); i += per {
		if !sleep(r, pause) {
			return
		}
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": strings.Join(words[i:min(i+per, len(words))], "")}})
	}
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": rep.stopReason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": rep.out}})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func sleep(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

// Package promptcache adds provider prompt-caching breakpoints to requests whose feature
// opts in, and fingerprints the cacheable prefix to detect cache breakers.
//
// Rules (PLAN section 4):
//   - A request that already carries cache_control anywhere is left alone: the client
//     knows its prompt better than the gateway.
//   - The breakpoint goes on the last stable block: the last system block, or the last
//     tool when there is no system prompt. Conversation turns are not marked.
//   - Prefixes shorter than the model's minimum cacheable length are not marked, because
//     the provider would ignore the marker anyway.
package promptcache

import (
	"bytes"
	"encoding/json"

	"github.com/sachin-nsk/tokengate/gateway/internal/message"
)

var ephemeral = json.RawMessage(`{"type":"ephemeral"}`)

// PrefixHash fingerprints tools and system, the part of the prompt a cache can reuse.
func PrefixHash(r *message.Request) string {
	return r.Hash([]string{"tools", "system"}, r.Model)
}

// HasCacheControl reports whether the client set any cache_control itself.
func HasCacheControl(r *message.Request) bool {
	if raw := r.Raw("cache_control"); len(raw) > 0 && string(raw) != "null" {
		return true
	}
	for _, k := range []string{"tools", "system", "messages"} {
		if bytes.Contains(r.Raw(k), []byte(`"cache_control"`)) {
			return true
		}
	}
	return false
}

// Inject adds a breakpoint when the prefix is at least minTokens long (estimated at four
// bytes per token). It reports whether the request changed.
func Inject(r *message.Request, minTokens int) bool {
	if HasCacheControl(r) {
		return false
	}
	tools, system := r.Raw("tools"), r.Raw("system")
	if (len(tools)+len(system))/4 < minTokens {
		return false
	}
	if len(system) > 0 && string(system) != "null" {
		if marked, ok := markSystem(system); ok {
			r.SetRaw("system", marked)
			return true
		}
	}
	if len(tools) > 0 {
		if marked, ok := markLast(tools); ok {
			r.SetRaw("tools", marked)
			return true
		}
	}
	return false
}

func markSystem(system json.RawMessage) (json.RawMessage, bool) {
	var s string
	if json.Unmarshal(system, &s) == nil {
		if s == "" {
			return nil, false
		}
		b, err := json.Marshal([]map[string]any{{"type": "text", "text": s, "cache_control": ephemeral}})
		return b, err == nil
	}
	return markLast(system)
}

// markLast sets cache_control on the last object of a JSON array, keeping its other
// fields untouched.
func markLast(arr json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if json.Unmarshal(arr, &items) != nil || len(items) == 0 {
		return nil, false
	}
	var last map[string]json.RawMessage
	if json.Unmarshal(items[len(items)-1], &last) != nil {
		return nil, false
	}
	last["cache_control"] = ephemeral
	b, err := json.Marshal(last)
	if err != nil {
		return nil, false
	}
	items[len(items)-1] = b
	out, err := json.Marshal(items)
	return out, err == nil
}

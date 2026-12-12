// Package message reads and rewrites Messages API request bodies without losing fields
// it does not know about (ADR 0003). Untouched requests are forwarded byte for byte.
package message

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Request is a parsed request body. Only top-level keys are decoded; nested values stay raw.
type Request struct {
	fields map[string]json.RawMessage
	orig   []byte
	dirty  bool

	Model  string
	Stream bool
}

// Parse decodes the top level of a request body and validates the fields the gateway uses.
func Parse(body []byte) (*Request, error) {
	r := &Request{orig: body}
	if err := json.Unmarshal(body, &r.fields); err != nil {
		return nil, errors.New("request body must be a JSON object")
	}
	if raw, ok := r.fields["model"]; !ok || json.Unmarshal(raw, &r.Model) != nil || r.Model == "" {
		return nil, errors.New("model: field required and must be a non-empty string")
	}
	if raw, ok := r.fields["stream"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &r.Stream); err != nil {
			return nil, errors.New("stream: must be a boolean")
		}
	}
	return r, nil
}

// Raw returns the raw value of a top-level field, or nil.
func (r *Request) Raw(key string) json.RawMessage { return r.fields[key] }

// Set replaces a top-level field with the JSON encoding of v.
func (r *Request) Set(key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", key, err)
	}
	r.SetRaw(key, b)
	return nil
}

// SetRaw replaces a top-level field with raw JSON.
func (r *Request) SetRaw(key string, raw json.RawMessage) {
	r.fields[key] = raw
	r.dirty = true
}

// Delete removes a top-level field, if present.
func (r *Request) Delete(key string) {
	if _, ok := r.fields[key]; !ok {
		return
	}
	delete(r.fields, key)
	r.dirty = true
}

// SetModel changes the model the request will be sent to.
func (r *Request) SetModel(m string) {
	if m == r.Model {
		return
	}
	r.Model = m
	_ = r.Set("model", m) // a string always encodes
}

// Keys returns the top-level field names, sorted.
func (r *Request) Keys() []string {
	out := make([]string, 0, len(r.fields))
	for k := range r.fields {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Modified reports whether the body differs from what the client sent.
func (r *Request) Modified() bool { return r.dirty }

// Body returns the body to send upstream: the original bytes unless something changed.
func (r *Request) Body() ([]byte, error) {
	if !r.dirty {
		return r.orig, nil
	}
	return json.Marshal(r.fields)
}

// Clone returns an independent copy, so retries can rewrite the request again.
func (r *Request) Clone() *Request {
	c := *r
	c.fields = make(map[string]json.RawMessage, len(r.fields))
	for k, v := range r.fields {
		c.fields[k] = v
	}
	return &c
}

// Hash returns a 128-bit hex digest of the canonical JSON of the given top-level fields
// (missing fields hash as null) plus extra strings. Object keys are sorted by re-encoding,
// so semantically equal requests hash equally regardless of key order or whitespace.
func (r *Request) Hash(keys []string, extra ...string) string {
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write(canonical(r.fields[k]))
		h.Write([]byte{0})
	}
	for _, e := range extra {
		h.Write([]byte(e))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func canonical(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("null")
	}
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

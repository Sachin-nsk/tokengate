// Package usage extracts token usage and outcome fields from Anthropic Messages API
// responses, both plain JSON and server-sent event streams, without buffering the stream.
package usage

import (
	"bytes"
	"encoding/json"
)

// Usage holds the token counts reported by the provider.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
}

// Add returns the element-wise sum of u and o.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + o.InputTokens,
		OutputTokens:     u.OutputTokens + o.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + o.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + o.CacheWriteTokens,
	}
}

// Result is what the gateway learns from one upstream response.
type Result struct {
	MessageID  string
	Model      string
	StopReason string
	ErrorType  string
	Usage      Usage
	// Text is the concatenated text content. Only filled for non-streaming responses,
	// where it is used for response validation.
	Text string
}

// wireUsage uses pointers so that fields missing from a partial update (message_delta)
// do not overwrite values seen earlier.
type wireUsage struct {
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	CacheReadTokens  *int64 `json:"cache_read_input_tokens"`
	CacheWriteTokens *int64 `json:"cache_creation_input_tokens"`
}

func (w *wireUsage) applyTo(u *Usage) {
	if w == nil {
		return
	}
	if w.InputTokens != nil {
		u.InputTokens = *w.InputTokens
	}
	if w.OutputTokens != nil {
		u.OutputTokens = *w.OutputTokens
	}
	if w.CacheReadTokens != nil {
		u.CacheReadTokens = *w.CacheReadTokens
	}
	if w.CacheWriteTokens != nil {
		u.CacheWriteTokens = *w.CacheWriteTokens
	}
}

type wireMessage struct {
	Type       string     `json:"type"`
	ID         string     `json:"id"`
	Model      string     `json:"model"`
	StopReason *string    `json:"stop_reason"`
	Usage      *wireUsage `json:"usage"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Error *struct {
		Type string `json:"type"`
	} `json:"error"`
}

// FromJSON parses a non-streaming response body (a message or an error object).
func FromJSON(body []byte) (Result, error) {
	var m wireMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return Result{}, err
	}
	var r Result
	if m.Error != nil {
		r.ErrorType = m.Error.Type
		return r, nil
	}
	r.MessageID, r.Model = m.ID, m.Model
	if m.StopReason != nil {
		r.StopReason = *m.StopReason
	}
	m.Usage.applyTo(&r.Usage)
	var text bytes.Buffer
	for _, c := range m.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	r.Text = text.String()
	return r, nil
}

// maxLine bounds memory used for one SSE line we need to parse. Content deltas can be
// larger; they are skipped without being retained.
const maxLine = 1 << 20

// SSEParser observes a Messages API event stream. It implements io.Writer so the proxy
// can tee upstream bytes into it while forwarding them unchanged to the client.
type SSEParser struct {
	// CollectText accumulates text deltas into Result.Text (used for shadow samples).
	CollectText bool

	res      Result
	text     bytes.Buffer
	event    string
	line     []byte
	skipping bool // current line is irrelevant or too long; discard until newline
}

// Write consumes a chunk of the stream. It never returns an error.
func (p *SSEParser) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			p.appendPartial(b)
			break
		}
		p.appendPartial(b[:i])
		p.handleLine(bytes.TrimSuffix(p.line, []byte{'\r'}))
		p.line, p.skipping = p.line[:0], false
		b = b[i+1:]
	}
	return n, nil
}

func (p *SSEParser) appendPartial(b []byte) {
	if p.skipping {
		return
	}
	if len(p.line)+len(b) > maxLine {
		p.skipping, p.line = true, p.line[:0]
		return
	}
	// Only lines we may parse are kept: "event:" lines and data for interesting events.
	if len(p.line) == 0 && len(b) > 0 && !p.wantLine(b) {
		p.skipping = true
		return
	}
	p.line = append(p.line, b...)
}

// wantLine decides from a line's first bytes whether it is worth retaining.
func (p *SSEParser) wantLine(start []byte) bool {
	if start[0] == 'e' {
		return true // event:
	}
	if start[0] == 'd' {
		switch p.event {
		case "message_start", "message_delta", "error":
			return true
		case "content_block_delta":
			return p.CollectText
		}
	}
	return false
}

func (p *SSEParser) handleLine(line []byte) {
	if p.skipping {
		return
	}
	if len(line) == 0 { // a blank line ends the event
		p.event = ""
		return
	}
	switch {
	case bytes.HasPrefix(line, []byte("event:")):
		p.event = string(bytes.TrimSpace(line[len("event:"):]))
	case bytes.HasPrefix(line, []byte("data:")):
		p.handleData(bytes.TrimSpace(line[len("data:"):]))
	}
}

func (p *SSEParser) handleData(data []byte) {
	switch p.event {
	case "message_start":
		var ev struct {
			Message wireMessage `json:"message"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return
		}
		p.res.MessageID, p.res.Model = ev.Message.ID, ev.Message.Model
		ev.Message.Usage.applyTo(&p.res.Usage)
	case "message_delta":
		var ev struct {
			Delta struct {
				StopReason *string `json:"stop_reason"`
			} `json:"delta"`
			Usage *wireUsage `json:"usage"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return
		}
		if ev.Delta.StopReason != nil {
			p.res.StopReason = *ev.Delta.StopReason
		}
		ev.Usage.applyTo(&p.res.Usage)
	case "error":
		var ev struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &ev) == nil {
			p.res.ErrorType = ev.Error.Type
		}
	case "content_block_delta":
		var ev struct {
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if json.Unmarshal(data, &ev) == nil && ev.Delta.Type == "text_delta" {
			p.text.WriteString(ev.Delta.Text)
		}
	}
}

// Result returns what has been observed so far.
func (p *SSEParser) Result() Result {
	r := p.res
	r.Text = p.text.String()
	return r
}

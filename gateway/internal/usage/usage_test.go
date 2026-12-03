package usage

import (
	"strings"
	"testing"
)

const stream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-haiku-5-5","usage":{"input_tokens":120,"cache_creation_input_tokens":30,"cache_read_input_tokens":900,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n" +
	": keep-alive comment\n\n" +
	"event: message_delta\r\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}` + "\r\n\r\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func TestSSEParser(t *testing.T) {
	want := Result{
		MessageID: "msg_1", Model: "claude-haiku-5-5", StopReason: "end_turn",
		Usage: Usage{InputTokens: 120, OutputTokens: 42, CacheReadTokens: 900, CacheWriteTokens: 30},
	}
	for _, chunk := range []int{1, 3, 7, 64, len(stream)} {
		var p SSEParser
		for s := stream; len(s) > 0; {
			n := min(chunk, len(s))
			if _, err := p.Write([]byte(s[:n])); err != nil {
				t.Fatal(err)
			}
			s = s[n:]
		}
		if got := p.Result(); got != want {
			t.Errorf("chunk %d: got %+v, want %+v", chunk, got, want)
		}
	}
}

func TestSSEParserCollectsTextOnlyWhenAsked(t *testing.T) {
	off := SSEParser{}
	_, _ = off.Write([]byte(stream))
	if off.Result().Text != "" {
		t.Fatal("text collected without CollectText")
	}
	on := SSEParser{CollectText: true}
	for i := range len(stream) { // byte by byte
		_, _ = on.Write([]byte{stream[i]})
	}
	if got := on.Result().Text; got != "hello" {
		t.Fatalf("text %q", got)
	}
}

func TestSSEParserError(t *testing.T) {
	var p SSEParser
	_, _ = p.Write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"x\"}}\n\n"))
	if got := p.Result().ErrorType; got != "overloaded_error" {
		t.Fatalf("ErrorType = %q", got)
	}
}

func TestSSEParserSkipsHugeDelta(t *testing.T) {
	var p SSEParser
	big := strings.Repeat("x", 3*maxLine)
	in := "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n" +
		"event: content_block_delta\ndata: {\"delta\":{\"text\":\"" + big + "\"}}\n\n" +
		"event: message_delta\ndata: {\"usage\":{\"output_tokens\":9}}\n\n"
	_, _ = p.Write([]byte(in))
	if u := p.Result().Usage; u.InputTokens != 5 || u.OutputTokens != 9 {
		t.Fatalf("usage = %+v", u)
	}
	if cap(p.line) > maxLine+1024 {
		t.Fatalf("parser retained %d bytes", cap(p.line))
	}
}

func TestMessageDeltaPartialUsageKeepsEarlierFields(t *testing.T) {
	var p SSEParser
	_, _ = p.Write([]byte("event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":7,\"cache_read_input_tokens\":3}}}\n\n" +
		"event: message_delta\ndata: {\"usage\":{\"output_tokens\":2,\"cache_read_input_tokens\":null}}\n\n"))
	want := Usage{InputTokens: 7, OutputTokens: 2, CacheReadTokens: 3}
	if got := p.Result().Usage; got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestFromJSON(t *testing.T) {
	tests := []struct {
		name string
		body string
		want Result
	}{
		{
			name: "message",
			body: `{"id":"msg_2","type":"message","model":"m","stop_reason":"max_tokens","content":[{"type":"text","text":"a"},{"type":"tool_use","id":"t"},{"type":"text","text":"b"}],"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":5,"unknown":1}}`,
			want: Result{MessageID: "msg_2", Model: "m", StopReason: "max_tokens", Text: "ab", Usage: Usage{InputTokens: 10, OutputTokens: 20, CacheWriteTokens: 5}},
		},
		{
			name: "error",
			body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`,
			want: Result{ErrorType: "rate_limit_error"},
		},
		{
			name: "null usage",
			body: `{"id":"x","usage":null}`,
			want: Result{MessageID: "x"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromJSON([]byte(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
	if _, err := FromJSON([]byte("not json")); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func BenchmarkSSEParser(b *testing.B) {
	in := []byte(stream)
	b.SetBytes(int64(len(in)))
	for b.Loop() {
		var p SSEParser
		_, _ = p.Write(in)
	}
}

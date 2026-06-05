package drivers

import (
	"strings"
	"testing"
)

func TestReadAnthropicSSE(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"model":"m"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","text":"think"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n"))

	events, err := readAnthropicSSE(input)
	if err != nil {
		t.Fatalf("readAnthropicSSE: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("event count = %d, want 5: %#v", len(events), events)
	}
	if events[1]["type"] != "content_block_start" {
		t.Fatalf("event[1] = %#v", events[1])
	}
	block := events[1]["content_block"].(map[string]any)
	if block["type"] != "thinking" {
		t.Fatalf("content block = %#v", block)
	}
	delta := events[2]["delta"].(map[string]any)
	if delta["type"] != "thinking_delta" || delta["text"] != "think" {
		t.Fatalf("delta = %#v", delta)
	}
}

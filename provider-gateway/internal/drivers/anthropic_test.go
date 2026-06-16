package drivers

import (
	"reflect"
	"strings"
	"testing"

	"relay-provider-gateway/internal/protocol"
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
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":5,"output_tokens":1,"cache_read_input_tokens":2}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n"))

	events, err := readAnthropicSSE(input)
	if err != nil {
		t.Fatalf("readAnthropicSSE: %v", err)
	}
	if len(events) != 6 {
		t.Fatalf("event count = %d, want 6: %#v", len(events), events)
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
	messageDelta := events[4]
	cacheUsage := messageDelta["cache_usage"].(map[string]any)
	if cacheUsage["cache_read_input_tokens"].(float64) != 2 {
		t.Fatalf("cache_usage = %#v", cacheUsage)
	}
}

func TestReadAnthropicSSEStreamEmitsEventsBeforeReturn(t *testing.T) {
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
	var emitted []protocol.Event

	events, err := readAnthropicSSEStream(input, func(event protocol.Event) error {
		emitted = append(emitted, event)
		return nil
	})
	if err != nil {
		t.Fatalf("readAnthropicSSEStream: %v", err)
	}
	if !reflect.DeepEqual(emitted, events) {
		t.Fatalf("emitted events differ from returned events\nemitted=%#v\nreturned=%#v", emitted, events)
	}
	assertEvent(t, emitted, 2, "content_block_delta", 0)
}

package drivers

import (
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"relay-provider-gateway/internal/protocol"
)

func TestReadOpenAIChatSSETextAndReasoning(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`data: {"id":"chatcmpl_123","model":"provider-model","service_tier":"default","system_fingerprint":"fp_abc","choices":[{"delta":{"reasoning_content":"think "}}]}`,
		``,
		`data: {"choices":[{"delta":{"reasoning_content":"more"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"Hello"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":" world"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":2}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n"))

	events, err := readOpenAIChatSSE(input, "fallback-model")
	if err != nil {
		t.Fatalf("readOpenAIChatSSE: %v", err)
	}
	assertEvent(t, events, 0, "message_start", -1)
	assertEvent(t, events, 1, "content_block_start", 0)
	assertEvent(t, events, 2, "content_block_delta", 0)
	assertEvent(t, events, 3, "content_block_delta", 0)
	assertEvent(t, events, 4, "content_block_start", 1)
	assertEvent(t, events, 5, "content_block_delta", 1)
	assertEvent(t, events, 6, "content_block_delta", 1)
	assertEvent(t, events, 7, "content_block_stop", 0)
	assertEvent(t, events, 8, "content_block_stop", 1)
	assertEvent(t, events, 9, "message_delta", -1)
	assertEvent(t, events, 10, "message_stop", -1)

	msg := events[0]["message"].(map[string]any)
	if msg["model"] != "provider-model" {
		t.Fatalf("message model = %#v", msg["model"])
	}
	thinkingDelta := events[2]["delta"].(map[string]any)
	if thinkingDelta["type"] != "thinking_delta" || thinkingDelta["thinking"] != "think " {
		t.Fatalf("thinking delta = %#v", thinkingDelta)
	}
	textDelta := events[6]["delta"].(map[string]any)
	if textDelta["type"] != "text_delta" || textDelta["text"] != " world" {
		t.Fatalf("text delta = %#v", textDelta)
	}
	messageDelta := events[9]["delta"].(map[string]any)
	if messageDelta["stop_reason"] != "end_turn" {
		t.Fatalf("message delta = %#v", messageDelta)
	}
	usage := events[9]["usage"].(map[string]any)
	if usage["prompt_tokens"].(float64) != 3 || usage["completion_tokens"].(float64) != 4 {
		t.Fatalf("usage = %#v", usage)
	}
	if events[9]["response_id"] != "chatcmpl_123" {
		t.Fatalf("response_id = %#v", events[9])
	}
	cacheUsage := events[9]["cache_usage"].(map[string]any)
	if cacheUsage["cached_tokens"].(float64) != 2 {
		t.Fatalf("cache_usage = %#v", cacheUsage)
	}
	diagnostics := events[9]["diagnostics"].(map[string]any)
	if diagnostics["service_tier"] != "default" || diagnostics["system_fingerprint"] != "fp_abc" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
}

func TestReadOpenAIChatSSEStreamEmitsEventsBeforeReturn(t *testing.T) {
	input := newGatedReader(strings.Join([]string{
		`data: {"id":"chatcmpl_123","model":"provider-model","choices":[{"delta":{"content":"Hello"}}]}`,
		``,
	}, "\n"), strings.Join([]string{
		`data: {"choices":[{"delta":{"content":" world"},"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n"))
	defer input.release()
	var emitted []protocol.Event
	deltaEmitted := make(chan struct{})
	var deltaOnce sync.Once
	done := make(chan struct{})
	var events []protocol.Event
	var err error

	go func() {
		defer close(done)
		events, err = readOpenAIChatSSEStream(input, "fallback-model", func(event protocol.Event) error {
			if event["type"] == "content_block_delta" {
				deltaOnce.Do(func() { close(deltaEmitted) })
			}
			emitted = append(emitted, event)
			return nil
		})
	}()

	select {
	case <-deltaEmitted:
	case <-time.After(time.Second):
		t.Fatal("readOpenAIChatSSEStream did not emit a delta before the gated reader was released")
	}
	select {
	case <-done:
		t.Fatal("readOpenAIChatSSEStream returned before gated reader was released")
	default:
	}
	input.release()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("readOpenAIChatSSEStream did not return after the gated reader was released")
	}
	if err != nil {
		t.Fatalf("readOpenAIChatSSEStream: %v", err)
	}
	if !reflect.DeepEqual(emitted, events) {
		t.Fatalf("emitted events differ from returned events\nemitted=%#v\nreturned=%#v", emitted, events)
	}
	assertEvent(t, emitted, 2, "content_block_delta", 0)
}

type gatedReader struct {
	first    *strings.Reader
	rest     *strings.Reader
	released chan struct{}
	once     sync.Once
}

func newGatedReader(first, rest string) *gatedReader {
	return &gatedReader{
		first:    strings.NewReader(first),
		rest:     strings.NewReader(rest),
		released: make(chan struct{}),
	}
}

func (r *gatedReader) Read(p []byte) (int, error) {
	if r.first.Len() > 0 {
		return r.first.Read(p)
	}
	<-r.released
	if r.rest.Len() > 0 {
		return r.rest.Read(p)
	}
	return 0, io.EOF
}

func (r *gatedReader) release() {
	r.once.Do(func() { close(r.released) })
}

func TestReadOpenAIChatSSEStreamEmitsAllReturnedEvents(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`data: {"id":"chatcmpl_123","model":"provider-model","choices":[{"delta":{"content":"Hello"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":" world"},"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n"))
	var emitted []protocol.Event

	events, err := readOpenAIChatSSEStream(input, "fallback-model", func(event protocol.Event) error {
		emitted = append(emitted, event)
		return nil
	})
	if err != nil {
		t.Fatalf("readOpenAIChatSSEStream: %v", err)
	}
	if !reflect.DeepEqual(emitted, events) {
		t.Fatalf("emitted events differ from returned events\nemitted=%#v\nreturned=%#v", emitted, events)
	}
	assertEvent(t, emitted, 2, "content_block_delta", 0)
}

func TestReadOpenAIChatSSEToolCalls(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"I will call a tool."}}]}`,
		``,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\""}}]}}]}`,
		``,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":":\"README.md\"}"}}]},"finish_reason":"tool_calls"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n"))

	events, err := readOpenAIChatSSE(input, "fallback-model")
	if err != nil {
		t.Fatalf("readOpenAIChatSSE: %v", err)
	}
	assertEvent(t, events, 1, "content_block_start", 0)
	assertEvent(t, events, 2, "content_block_delta", 0)
	assertEvent(t, events, 3, "content_block_stop", 0)
	assertEvent(t, events, 4, "content_block_start", 1)
	assertEvent(t, events, 5, "content_block_delta", 1)
	assertEvent(t, events, 6, "content_block_stop", 1)
	assertEvent(t, events, 7, "message_delta", -1)
	assertEvent(t, events, 8, "message_stop", -1)

	block := events[4]["content_block"].(map[string]any)
	if block["type"] != "tool_use" || block["id"] != "call_1" || block["name"] != "read_file" {
		t.Fatalf("tool block = %#v", block)
	}
	delta := events[5]["delta"].(map[string]any)
	if delta["type"] != "input_json_delta" || delta["partial_json"] != `{"path":"README.md"}` {
		t.Fatalf("tool delta = %#v", delta)
	}
	messageDelta := events[7]["delta"].(map[string]any)
	if messageDelta["stop_reason"] != "tool_use" {
		t.Fatalf("message delta = %#v", messageDelta)
	}
}

func assertEvent(t *testing.T, events []protocol.Event, index int, eventType string, blockIndex int) {
	t.Helper()
	if len(events) <= index {
		t.Fatalf("missing event %d in %#v", index, events)
	}
	if events[index]["type"] != eventType {
		t.Fatalf("event[%d] type = %#v, want %q: %#v", index, events[index]["type"], eventType, events[index])
	}
	if blockIndex >= 0 && intFromAny(events[index]["index"]) != blockIndex {
		t.Fatalf("event[%d] index = %#v, want %d: %#v", index, events[index]["index"], blockIndex, events[index])
	}
}

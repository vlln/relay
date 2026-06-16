package drivers

import (
	"reflect"
	"strings"
	"testing"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

func TestBuildOpenAIResponsesPayload(t *testing.T) {
	req := protocol.Request{
		System: "You are concise.",
		Messages: []protocol.ContextMessage{
			{Role: "user", Content: "hello"},
			{Role: "assistant", Content: []any{
				map[string]any{"type": "text", "text": "I will inspect."},
				map[string]any{"type": "tool_use", "id": "call_1", "name": "read_file", "input": map[string]any{"path": "README.md"}},
			}},
			{Role: "user", Content: []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "content"},
			}},
		},
		Tools: []protocol.ToolDefinition{{
			Name:       "read_file",
			Parameters: map[string]any{"type": "object"},
		}},
		Options: protocol.Options{
			MaxTokens:  123,
			SessionID:  "session-123",
			TimeoutMs:  5000,
			MaxRetries: 2,
			Reasoning: protocol.Reasoning{
				Effort:  "medium",
				Display: "summary",
			},
		},
	}

	payload := buildOpenAIResponsesPayload(config.Resolved{ProviderModel: "gpt-test"}, req)
	if payload["model"] != "gpt-test" || payload["instructions"] != "You are concise." || payload["max_output_tokens"] != 123 {
		t.Fatalf("payload basics = %#v", payload)
	}
	if payload["user"] != "session-123" {
		t.Fatalf("payload user = %#v", payload)
	}
	input := payload["input"].([]map[string]any)
	if len(input) != 4 {
		t.Fatalf("input = %#v", input)
	}
	if input[1]["role"] != "assistant" || input[1]["content"] != "I will inspect." {
		t.Fatalf("assistant text input = %#v", input[1])
	}
	if input[2]["type"] != "function_call" || input[2]["call_id"] != "call_1" || input[2]["name"] != "read_file" {
		t.Fatalf("function call input = %#v", input[2])
	}
	if input[3]["type"] != "function_call_output" || input[3]["call_id"] != "call_1" || input[3]["output"] != "content" {
		t.Fatalf("function output input = %#v", input[3])
	}
	tools := payload["tools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["type"] != "function" || tools[0]["name"] != "read_file" {
		t.Fatalf("tools = %#v", tools)
	}
	reasoning := payload["reasoning"].(map[string]any)
	if reasoning["effort"] != "medium" || reasoning["summary"] != "summary" {
		t.Fatalf("reasoning = %#v", reasoning)
	}
}

func TestReadOpenAIResponsesSSETextReasoningAndUsage(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_123","model":"gpt-responses","service_tier":"default"}}`,
		``,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"think "}`,
		``,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"more"}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"Hello"}`,
		``,
		`data: {"type":"response.output_text.delta","delta":" world"}`,
		``,
		`data: {"type":"response.completed","response":{"id":"resp_123","model":"gpt-responses","status":"completed","usage":{"input_tokens":5,"output_tokens":6,"prompt_tokens_details":{"cached_tokens":3}}}}`,
		``,
	}, "\n"))

	events, err := readOpenAIResponsesSSE(input, "fallback")
	if err != nil {
		t.Fatalf("readOpenAIResponsesSSE: %v", err)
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
	if msg["model"] != "gpt-responses" {
		t.Fatalf("message model = %#v", msg)
	}
	thinkingDelta := events[2]["delta"].(map[string]any)
	if thinkingDelta["type"] != "thinking_delta" || thinkingDelta["thinking"] != "think " {
		t.Fatalf("thinking delta = %#v", thinkingDelta)
	}
	textDelta := events[6]["delta"].(map[string]any)
	if textDelta["type"] != "text_delta" || textDelta["text"] != " world" {
		t.Fatalf("text delta = %#v", textDelta)
	}
	usage := events[9]["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 5 || usage["output_tokens"].(float64) != 6 {
		t.Fatalf("usage = %#v", usage)
	}
	if events[9]["response_id"] != "resp_123" {
		t.Fatalf("response_id = %#v", events[9])
	}
	cacheUsage := events[9]["cache_usage"].(map[string]any)
	if cacheUsage["cached_tokens"].(float64) != 3 {
		t.Fatalf("cache_usage = %#v", cacheUsage)
	}
	diagnostics := events[9]["diagnostics"].(map[string]any)
	if diagnostics["service_tier"] != "default" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
}

func TestReadOpenAIResponsesSSEStreamEmitsEventsBeforeReturn(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_123","model":"gpt-responses"}}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"Hello"}`,
		``,
		`data: {"type":"response.output_text.delta","delta":" world"}`,
		``,
		`data: {"type":"response.completed","response":{"id":"resp_123","model":"gpt-responses","status":"completed"}}`,
		``,
	}, "\n"))
	var emitted []protocol.Event

	events, err := readOpenAIResponsesSSEStream(input, "fallback", func(event protocol.Event) error {
		emitted = append(emitted, event)
		return nil
	})
	if err != nil {
		t.Fatalf("readOpenAIResponsesSSEStream: %v", err)
	}
	if !reflect.DeepEqual(emitted, events) {
		t.Fatalf("emitted events differ from returned events\nemitted=%#v\nreturned=%#v", emitted, events)
	}
	assertEvent(t, emitted, 2, "content_block_delta", 0)
}

func TestReadOpenAIResponsesSSEToolCall(t *testing.T) {
	input := strings.NewReader(strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"I will call a tool."}`,
		``,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"item_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":""}}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"item_id":"item_1","delta":"{\"path\""}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"item_id":"item_1","delta":":\"README.md\"}"}`,
		``,
		`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"item_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"README.md\"}"}}`,
		``,
		`data: {"type":"response.completed","response":{"status":"completed"}}`,
		``,
	}, "\n"))

	events, err := readOpenAIResponsesSSE(input, "fallback")
	if err != nil {
		t.Fatalf("readOpenAIResponsesSSE: %v", err)
	}
	assertEvent(t, events, 1, "content_block_start", 0)
	assertEvent(t, events, 2, "content_block_delta", 0)
	assertEvent(t, events, 3, "content_block_stop", 0)
	assertEvent(t, events, 4, "content_block_start", 1)
	assertEvent(t, events, 5, "content_block_delta", 1)
	assertEvent(t, events, 6, "content_block_stop", 1)
	assertEvent(t, events, 7, "message_delta", -1)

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

package drivers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

type OpenAIChat struct{}

func (OpenAIChat) Generate(ctx context.Context, resolved config.Resolved, req protocol.Request) ([]protocol.Event, error) {
	return OpenAIChat{}.generate(ctx, resolved, req, nil)
}

func (OpenAIChat) GenerateStream(ctx context.Context, resolved config.Resolved, req protocol.Request, emit EventSink) ([]protocol.Event, error) {
	return OpenAIChat{}.generate(ctx, resolved, req, emit)
}

func (OpenAIChat) generate(ctx context.Context, resolved config.Resolved, req protocol.Request, emit EventSink) ([]protocol.Event, error) {
	baseURL := strings.TrimRight(resolved.Channel.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	apiKey, err := channelAPIKey(resolved)
	if err != nil {
		return nil, err
	}
	payload := buildOpenAIChatPayload(resolved, req)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	timeout := requestTimeout(resolved, req.Options)
	httpClient := &http.Client{Timeout: timeout}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("openai chat API error %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return readOpenAIChatSSEStream(resp.Body, resolved.ProviderModel, emit)
}

func buildOpenAIChatPayload(resolved config.Resolved, req protocol.Request) map[string]any {
	maxTokens := req.Options.MaxTokens
	if maxTokens == 0 {
		maxTokens = resolved.Defaults.MaxTokens
	}
	if maxTokens == 0 {
		maxTokens = 4096
	}
	messages := normalizeOpenAIChatMessages(req.System, req.Messages)
	payload := map[string]any{
		"model":      resolved.ProviderModel,
		"messages":   messages,
		"stream":     true,
		"max_tokens": maxTokens,
	}
	if req.Options.Sampling.Temperature != nil {
		payload["temperature"] = *req.Options.Sampling.Temperature
	}
	if req.Options.Sampling.TopP != nil {
		payload["top_p"] = *req.Options.Sampling.TopP
	}
	if len(req.Options.Sampling.StopSequences) > 0 {
		payload["stop"] = req.Options.Sampling.StopSequences
	}
	if len(req.Tools) > 0 {
		payload["tools"] = normalizeOpenAIChatTools(req.Tools)
	}
	if len(req.Options.ToolChoice) > 0 {
		payload["tool_choice"] = req.Options.ToolChoice
	}
	if req.Options.ResponseFormat != nil {
		payload["response_format"] = req.Options.ResponseFormat
	}
	if req.Options.SessionID != "" {
		payload["user"] = req.Options.SessionID
	}
	for key, value := range req.Options.ProviderOptions {
		payload[key] = value
	}
	if req.Options.Reasoning.Effort != "" {
		payload["reasoning_effort"] = req.Options.Reasoning.Effort
	}
	return payload
}

func normalizeOpenAIChatMessages(system string, messages []protocol.ContextMessage) []map[string]any {
	result := make([]map[string]any, 0, len(messages)+1)
	if system != "" {
		result = append(result, map[string]any{"role": "system", "content": system})
	}
	for _, msg := range messages {
		switch msg.Role {
		case "user":
			if blocks, ok := msg.Content.([]any); ok {
				for _, block := range blocks {
					bm, _ := block.(map[string]any)
					if bm == nil || bm["type"] != "tool_result" {
						continue
					}
					result = append(result, map[string]any{
						"role":         "tool",
						"tool_call_id": bm["tool_use_id"],
						"content":      bm["content"],
					})
				}
				if len(blocks) > 0 {
					continue
				}
			}
			result = append(result, map[string]any{"role": "user", "content": stringifyContent(msg.Content)})
		case "assistant":
			result = append(result, normalizeOpenAIChatAssistant(msg.Content))
		}
	}
	return result
}

func normalizeOpenAIChatAssistant(content any) map[string]any {
	message := map[string]any{"role": "assistant"}
	blocks, ok := content.([]any)
	if !ok {
		message["content"] = stringifyContent(content)
		return message
	}
	var textParts []string
	var toolCalls []map[string]any
	for _, block := range blocks {
		bm, _ := block.(map[string]any)
		if bm == nil {
			continue
		}
		switch bm["type"] {
		case "text":
			if text, ok := bm["text"].(string); ok {
				textParts = append(textParts, text)
			}
		case "tool_use":
			input := bm["input"]
			args, _ := json.Marshal(input)
			toolCalls = append(toolCalls, map[string]any{
				"id":   bm["id"],
				"type": "function",
				"function": map[string]any{
					"name":      bm["name"],
					"arguments": string(args),
				},
			})
		}
	}
	message["content"] = strings.Join(textParts, "")
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	return message
}

func stringifyContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	default:
		data, _ := json.Marshal(v)
		return string(data)
	}
}

func normalizeOpenAIChatTools(tools []protocol.ToolDefinition) []map[string]any {
	result := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.Parameters
		if schema == nil {
			schema = tool.InputSchema
		}
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		result = append(result, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        tool.Name,
				"description": tool.Description,
				"parameters":  schema,
			},
		})
	}
	return result
}

type openAIChatAccumulator struct {
	model            string
	textStarted      bool
	textIndex        int
	thinkingStarted  bool
	thinkingIndex    int
	toolCalls        map[int]*openAIToolCallAccum
	nextBlockIndex   int
	stopReason       string
	usage            map[string]any
	responseID       string
	cacheUsage       map[string]any
	diagnostics      map[string]any
	normalizedEvents []protocol.Event
}

type openAIToolCallAccum struct {
	id        string
	name      string
	arguments strings.Builder
}

func readOpenAIChatSSE(r io.Reader, fallbackModel string) ([]protocol.Event, error) {
	return readOpenAIChatSSEStream(r, fallbackModel, nil)
}

func readOpenAIChatSSEStream(r io.Reader, fallbackModel string, emit EventSink) ([]protocol.Event, error) {
	acc := &openAIChatAccumulator{
		model:         fallbackModel,
		textIndex:     -1,
		thinkingIndex: -1,
		toolCalls:     make(map[int]*openAIToolCallAccum),
	}
	acc.normalizedEvents = append(acc.normalizedEvents, protocol.Event{
		"type": "message_start",
		"message": map[string]any{
			"model":   fallbackModel,
			"role":    "assistant",
			"content": []any{},
		},
	})
	emitted := 0
	var err error
	emitted, err = emitNewEvents(acc.normalizedEvents, emitted, emit)
	if err != nil {
		return acc.normalizedEvents, err
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(data), &raw); err != nil {
			return nil, fmt.Errorf("decode SSE event: %w", err)
		}
		acc.consume(raw)
		emitted, err = emitNewEvents(acc.normalizedEvents, emitted, emit)
		if err != nil {
			return acc.normalizedEvents, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	acc.finish()
	emitted, err = emitNewEvents(acc.normalizedEvents, emitted, emit)
	if err != nil {
		return acc.normalizedEvents, err
	}
	return acc.normalizedEvents, nil
}

func (a *openAIChatAccumulator) consume(raw map[string]any) {
	if id, _ := raw["id"].(string); id != "" {
		a.responseID = id
	}
	if model, _ := raw["model"].(string); model != "" {
		a.model = model
		a.updateMessageStartModel(model)
	}
	if usage, ok := raw["usage"].(map[string]any); ok {
		a.usage = usage
		a.cacheUsage = cacheUsageFromUsage(usage)
	}
	if serviceTier, _ := raw["service_tier"].(string); serviceTier != "" {
		if a.diagnostics == nil {
			a.diagnostics = make(map[string]any)
		}
		a.diagnostics["service_tier"] = serviceTier
	}
	if fp, _ := raw["system_fingerprint"].(string); fp != "" {
		if a.diagnostics == nil {
			a.diagnostics = make(map[string]any)
		}
		a.diagnostics["system_fingerprint"] = fp
	}
	choices, _ := raw["choices"].([]any)
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		if choice == nil {
			continue
		}
		if finish, _ := choice["finish_reason"].(string); finish != "" {
			a.stopReason = mapOpenAIStopReason(finish)
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if reasoning, ok := delta["reasoning_content"].(string); ok && reasoning != "" {
			a.emitThinking(reasoning)
		}
		if content, ok := delta["content"].(string); ok && content != "" {
			a.emitText(content)
		}
		if toolCalls, ok := delta["tool_calls"].([]any); ok {
			a.accumulateToolCalls(toolCalls)
		}
	}
}

func (a *openAIChatAccumulator) updateMessageStartModel(model string) {
	if len(a.normalizedEvents) == 0 {
		return
	}
	msg, _ := a.normalizedEvents[0]["message"].(map[string]any)
	if msg == nil {
		return
	}
	msg["model"] = model
}

func (a *openAIChatAccumulator) emitText(text string) {
	if !a.textStarted {
		a.textStarted = true
		a.textIndex = a.nextContentBlockIndex()
		a.normalizedEvents = append(a.normalizedEvents, protocol.Event{
			"type": "content_block_start", "index": a.textIndex,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
	}
	a.normalizedEvents = append(a.normalizedEvents, protocol.Event{
		"type": "content_block_delta", "index": a.textIndex,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
}

func (a *openAIChatAccumulator) emitThinking(text string) {
	if !a.thinkingStarted {
		a.thinkingStarted = true
		a.thinkingIndex = a.nextContentBlockIndex()
		a.normalizedEvents = append(a.normalizedEvents, protocol.Event{
			"type": "content_block_start", "index": a.thinkingIndex,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		})
	}
	a.normalizedEvents = append(a.normalizedEvents, protocol.Event{
		"type": "content_block_delta", "index": a.thinkingIndex,
		"delta": map[string]any{"type": "thinking_delta", "thinking": text},
	})
}

func (a *openAIChatAccumulator) nextContentBlockIndex() int {
	index := a.nextBlockIndex
	a.nextBlockIndex++
	return index
}

func (a *openAIChatAccumulator) accumulateToolCalls(items []any) {
	for _, item := range items {
		call, _ := item.(map[string]any)
		if call == nil {
			continue
		}
		index := intFromAny(call["index"])
		accum := a.toolCalls[index]
		if accum == nil {
			accum = &openAIToolCallAccum{}
			a.toolCalls[index] = accum
		}
		if id, _ := call["id"].(string); id != "" {
			accum.id = id
		}
		fn, _ := call["function"].(map[string]any)
		if fn != nil {
			if name, _ := fn["name"].(string); name != "" {
				accum.name = name
			}
			if args, _ := fn["arguments"].(string); args != "" {
				accum.arguments.WriteString(args)
			}
		}
	}
}

func (a *openAIChatAccumulator) finish() {
	if a.thinkingStarted {
		a.normalizedEvents = append(a.normalizedEvents, protocol.Event{"type": "content_block_stop", "index": a.thinkingIndex})
	}
	if a.textStarted {
		a.normalizedEvents = append(a.normalizedEvents, protocol.Event{"type": "content_block_stop", "index": a.textIndex})
	}
	a.emitToolCalls()
	if a.stopReason == "" {
		a.stopReason = "end_turn"
	}
	a.normalizedEvents = append(a.normalizedEvents,
		protocol.Event{
			"type":        "message_delta",
			"delta":       map[string]any{"stop_reason": a.stopReason},
			"usage":       a.usage,
			"response_id": a.responseID,
			"cache_usage": a.cacheUsage,
			"diagnostics": a.diagnostics,
		},
		protocol.Event{"type": "message_stop"},
	)
}

func (a *openAIChatAccumulator) emitToolCalls() {
	keys := make([]int, 0, len(a.toolCalls))
	for key := range a.toolCalls {
		keys = append(keys, key)
	}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	for _, key := range keys {
		call := a.toolCalls[key]
		if call == nil || call.name == "" {
			continue
		}
		if call.id == "" {
			call.id = fmt.Sprintf("tool_call_%d", key)
		}
		index := a.nextContentBlockIndex()
		a.normalizedEvents = append(a.normalizedEvents,
			protocol.Event{
				"type": "content_block_start", "index": index,
				"content_block": map[string]any{"type": "tool_use", "id": call.id, "name": call.name, "input": map[string]any{}},
			},
			protocol.Event{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": call.arguments.String()},
			},
			protocol.Event{"type": "content_block_stop", "index": index},
		)
	}
}

func mapOpenAIStopReason(reason string) string {
	switch reason {
	case "tool_calls", "function_call":
		return "tool_use"
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	default:
		return reason
	}
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}

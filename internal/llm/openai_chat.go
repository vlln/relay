package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"relay/internal/contracts"
)

func generateOpenAIChat(ctx context.Context, target ModelTarget, apiKey string, req *contracts.ModelRequest, emit EventSink) ([]map[string]any, error) {
	payload := buildOpenAIChatPayload(target, req)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := newHTTPRequest(ctx, target, http.MethodPost, "/chat/completions", apiKey, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	resp, err := httpClientFor(target, req).Do(httpReq)
	if err != nil {
		return nil, wrapHTTPDoError("openai chat", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, classifyHTTPError("openai chat", resp)
	}
	return readOpenAIChatSSEStream(resp.Body, target.Model, emit)
}

func buildOpenAIChatPayload(target ModelTarget, req *contracts.ModelRequest) map[string]any {
	options := mergeOptions(req, target)
	payload := map[string]any{
		"model":      target.Model,
		"messages":   normalizeOpenAIChatMessages(req.System, req.Messages),
		"stream":     true,
		"max_tokens": effectiveMaxTokens(target, req),
	}
	if options.Sampling.Temperature != nil {
		payload["temperature"] = *options.Sampling.Temperature
	}
	if options.Sampling.TopP != nil {
		payload["top_p"] = *options.Sampling.TopP
	}
	if len(options.Sampling.StopSequences) > 0 {
		payload["stop"] = options.Sampling.StopSequences
	}
	if len(req.Tools) > 0 && target.Capabilities.Tools {
		payload["tools"] = normalizeOpenAITools(req.Tools, false)
	}
	if len(options.ToolChoice) > 0 {
		payload["tool_choice"] = options.ToolChoice
	}
	if options.ResponseFormat != nil {
		payload["response_format"] = options.ResponseFormat
	}
	if target.Capabilities.Reasoning && options.Reasoning.Effort != "" {
		payload["reasoning_effort"] = options.Reasoning.Effort
	}
	return payload
}

func normalizeOpenAIChatMessages(system string, messages []contracts.ContextMessage) []map[string]any {
	result := make([]map[string]any, 0, len(messages)+1)
	if system != "" {
		result = append(result, map[string]any{"role": "system", "content": system})
	}
	for _, msg := range messages {
		switch msg.Role {
		case "user":
			// User messages may contain tool_result blocks (Anthropic convention)
			// or be plain text. They never contain a mix of text and tool_result
			// blocks — that invariant is enforced by the caller (AppendToolResults
			// writes tool results as separate messages).
			if blocks, err := msg.ContentBlocks(); err == nil && len(blocks) > 0 {
				for _, block := range blocks {
					if block.Type != "tool_result" {
						continue
					}
					input := block.Input
					if input == nil {
						input = map[string]any{}
					}
					result = append(result, map[string]any{
						"role":         "tool",
						"tool_call_id": input["tool_use_id"],
						"content":      input["content"],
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

func normalizeOpenAIChatAssistant(content json.RawMessage) map[string]any {
	message := map[string]any{"role": "assistant"}
	blocks, ok := assistantBlocks(content)
	if !ok {
		message["content"] = stringifyContent(content)
		return message
	}
	var textParts []string
	var toolCalls []map[string]any
	for _, bm := range blocks {
		switch bm["type"] {
		case "text":
			if text, ok := bm["text"].(string); ok {
				textParts = append(textParts, text)
			}
		case "tool_use":
			args, _ := json.Marshal(bm["input"])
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
	message["content"] = joinTextParts(textParts)
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	return message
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
	normalizedEvents []map[string]any
}

type openAIToolCallAccum struct {
	id        string
	name      string
	arguments strings.Builder
}

func readOpenAIChatSSEStream(r io.Reader, fallbackModel string, emit EventSink) ([]map[string]any, error) {
	acc := &openAIChatAccumulator{
		model:         fallbackModel,
		textIndex:     -1,
		thinkingIndex: -1,
		toolCalls:     make(map[int]*openAIToolCallAccum),
	}
	acc.normalizedEvents = append(acc.normalizedEvents, map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"model":   fallbackModel,
			"role":    "assistant",
			"content": []any{},
		},
	})
	emitted, err := emitNewEvents(acc.normalizedEvents, 0, emit)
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
	_, err = emitNewEvents(acc.normalizedEvents, emitted, emit)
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
	if msg != nil {
		msg["model"] = model
	}
}

func (a *openAIChatAccumulator) emitText(text string) {
	if !a.textStarted {
		a.textStarted = true
		a.textIndex = a.nextContentBlockIndex()
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{
			"type": "content_block_start", "index": a.textIndex,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
	}
	a.normalizedEvents = append(a.normalizedEvents, map[string]any{
		"type": "content_block_delta", "index": a.textIndex,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
}

func (a *openAIChatAccumulator) emitThinking(text string) {
	if !a.thinkingStarted {
		a.thinkingStarted = true
		a.thinkingIndex = a.nextContentBlockIndex()
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{
			"type": "content_block_start", "index": a.thinkingIndex,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		})
	}
	a.normalizedEvents = append(a.normalizedEvents, map[string]any{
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
		// Fallback: if index-based lookup fails, try ID-based lookup.
		// Some providers omit indices; matching by ID is more robust.
		if accum == nil {
			if id, _ := call["id"].(string); id != "" {
				for _, tc := range a.toolCalls {
					if tc != nil && tc.id == id {
						accum = tc
						break
					}
				}
			}
		}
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
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{"type": "content_block_stop", "index": a.thinkingIndex})
	}
	if a.textStarted {
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{"type": "content_block_stop", "index": a.textIndex})
	}
	a.emitToolCalls()
	if a.stopReason == "" {
		a.stopReason = "end_turn"
	}
	a.normalizedEvents = append(a.normalizedEvents,
		map[string]any{
			"type":        "message_delta",
			"delta":       map[string]any{"stop_reason": a.stopReason},
			"usage":       a.usage,
			"response_id": a.responseID,
			"cache_usage": a.cacheUsage,
			"diagnostics": a.diagnostics,
		},
		map[string]any{"type": "message_stop"},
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
			map[string]any{
				"type": "content_block_start", "index": index,
				"content_block": map[string]any{"type": "tool_use", "id": call.id, "name": call.name, "input": map[string]any{}},
			},
			map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": call.arguments.String()},
			},
			map[string]any{"type": "content_block_stop", "index": index},
		)
	}
}

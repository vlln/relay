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

func generateOpenAIResponses(ctx context.Context, target ModelTarget, apiKey string, req *contracts.ModelRequest, emit EventSink) ([]map[string]any, error) {
	payload := buildOpenAIResponsesPayload(target, req)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := newHTTPRequest(ctx, target, http.MethodPost, "/responses", apiKey, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	resp, err := httpClientFor(target, req).Do(httpReq)
	if err != nil {
		return nil, wrapHTTPDoError("openai responses", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, classifyHTTPError("openai responses", resp)
	}
	return readOpenAIResponsesSSEStream(resp.Body, target.Model, emit)
}

func buildOpenAIResponsesPayload(target ModelTarget, req *contracts.ModelRequest) map[string]any {
	options := mergeOptions(req, target)
	payload := map[string]any{
		"model":             target.Model,
		"input":             normalizeOpenAIResponsesInput(req.Messages),
		"stream":            true,
		"max_output_tokens": effectiveMaxTokens(target, req),
	}
	if req.System != "" {
		payload["instructions"] = req.System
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
		payload["tools"] = normalizeOpenAITools(req.Tools, true)
	}
	if len(options.ToolChoice) > 0 {
		payload["tool_choice"] = options.ToolChoice
	}
	if options.ResponseFormat != nil {
		payload["text"] = map[string]any{"format": options.ResponseFormat}
	}
	if target.Capabilities.Reasoning && (options.Reasoning.Effort != "" || options.Reasoning.Enabled != nil) {
		reasoning := map[string]any{}
		if options.Reasoning.Effort != "" {
			reasoning["effort"] = options.Reasoning.Effort
		}
		if options.Reasoning.Display != "" {
			reasoning["summary"] = options.Reasoning.Display
		}
		payload["reasoning"] = reasoning
	}
	return payload
}

func normalizeOpenAIResponsesInput(messages []contracts.ContextMessage) []map[string]any {
	result := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		switch msg.Role {
		case "user":
			if blocks, err := msg.ContentBlocks(); err == nil && len(blocks) > 0 {
				for _, block := range blocks {
					if block.Type != "tool_result" {
						continue
					}
					output := ""
					if block.Input != nil {
						if s, ok := block.Input["content"].(string); ok {
							output = s
						}
					}
					result = append(result, map[string]any{
						"type":    "function_call_output",
						"call_id": block.Input["tool_use_id"],
						"output":  output,
					})
				}
				if len(blocks) > 0 {
					continue
				}
			}
			result = append(result, map[string]any{"role": "user", "content": stringifyContent(msg.Content)})
		case "assistant":
			result = append(result, normalizeOpenAIResponsesAssistant(msg.Content)...)
		}
	}
	return result
}

func normalizeOpenAIResponsesAssistant(content json.RawMessage) []map[string]any {
	blocks, ok := assistantBlocks(content)
	if !ok {
		return []map[string]any{{"role": "assistant", "content": stringifyContent(content)}}
	}
	var result []map[string]any
	var textParts []string
	flushText := func() {
		if len(textParts) == 0 {
			return
		}
		result = append(result, map[string]any{"role": "assistant", "content": joinTextParts(textParts)})
		textParts = nil
	}
	for _, bm := range blocks {
		switch bm["type"] {
		case "text":
			if text, ok := bm["text"].(string); ok {
				textParts = append(textParts, text)
			}
		case "tool_use":
			flushText()
			args, _ := json.Marshal(bm["input"])
			result = append(result, map[string]any{
				"type":      "function_call",
				"call_id":   bm["id"],
				"name":      bm["name"],
				"arguments": string(args),
			})
		}
	}
	flushText()
	return result
}

type openAIResponsesAccumulator struct {
	model             string
	textStarted       bool
	textIndex         int
	thinkingStarted   bool
	thinkingIndex     int
	nextBlockIndex    int
	toolCallsByItemID map[string]*openAIResponsesToolCallAccum
	toolCallsByOutput map[int]*openAIResponsesToolCallAccum
	toolCallOrder     []*openAIResponsesToolCallAccum
	stopReason        string
	usage             map[string]any
	responseID        string
	cacheUsage        map[string]any
	diagnostics       map[string]any
	normalizedEvents  []map[string]any
}

type openAIResponsesToolCallAccum struct {
	itemID    string
	outputID  int
	callID    string
	name      string
	arguments strings.Builder
}

func readOpenAIResponsesSSEStream(r io.Reader, fallbackModel string, emit EventSink) ([]map[string]any, error) {
	acc := &openAIResponsesAccumulator{
		model:             fallbackModel,
		textIndex:         -1,
		thinkingIndex:     -1,
		toolCallsByItemID: make(map[string]*openAIResponsesToolCallAccum),
		toolCallsByOutput: make(map[int]*openAIResponsesToolCallAccum),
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

func (a *openAIResponsesAccumulator) consume(raw map[string]any) {
	eventType, _ := raw["type"].(string)
	switch eventType {
	case "response.created", "response.in_progress", "response.completed", "response.output_text.done":
		a.consumeResponse(raw)
	case "response.output_text.delta":
		if delta, _ := raw["delta"].(string); delta != "" {
			a.emitText(delta)
		}
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		if delta, _ := raw["delta"].(string); delta != "" {
			a.emitThinking(delta)
		}
	case "response.output_item.added", "response.output_item.done":
		a.consumeOutputItem(raw)
	case "response.function_call_arguments.delta":
		a.consumeFunctionCallArguments(raw, false)
	case "response.function_call_arguments.done":
		a.consumeFunctionCallArguments(raw, true)
	case "error":
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{"type": "error", "error": raw["error"]})
	}
}

func (a *openAIResponsesAccumulator) consumeResponse(raw map[string]any) {
	response, _ := raw["response"].(map[string]any)
	if response == nil {
		return
	}
	if model, _ := response["model"].(string); model != "" {
		a.model = model
		a.updateMessageStartModel(model)
	}
	if id, _ := response["id"].(string); id != "" {
		a.responseID = id
	}
	if usage, ok := response["usage"].(map[string]any); ok {
		a.usage = usage
		a.cacheUsage = cacheUsageFromUsage(usage)
	}
	if serviceTier, _ := response["service_tier"].(string); serviceTier != "" {
		if a.diagnostics == nil {
			a.diagnostics = make(map[string]any)
		}
		a.diagnostics["service_tier"] = serviceTier
	}
	if status, _ := response["status"].(string); status == "incomplete" {
		a.stopReason = "max_tokens"
	}
	if reason, _ := response["finish_reason"].(string); reason != "" {
		a.stopReason = mapOpenAIStopReason(reason)
	}
	if details, _ := response["incomplete_details"].(map[string]any); details != nil {
		if reason, _ := details["reason"].(string); reason == "max_output_tokens" {
			a.stopReason = "max_tokens"
		}
	}
}

func (a *openAIResponsesAccumulator) consumeOutputItem(raw map[string]any) {
	item, _ := raw["item"].(map[string]any)
	if item == nil {
		return
	}
	if itemType, _ := item["type"].(string); itemType != "function_call" {
		return
	}
	call := a.toolCallForItem(item, intFromAny(raw["output_index"]))
	if name, _ := item["name"].(string); name != "" {
		call.name = name
	}
	if callID, _ := item["call_id"].(string); callID != "" {
		call.callID = callID
	}
	if args, _ := item["arguments"].(string); args != "" {
		call.arguments.Reset()
		call.arguments.WriteString(args)
	}
}

func (a *openAIResponsesAccumulator) consumeFunctionCallArguments(raw map[string]any, done bool) {
	call := a.toolCallForEvent(raw)
	if call == nil {
		return
	}
	if done {
		if args, _ := raw["arguments"].(string); args != "" {
			call.arguments.Reset()
			call.arguments.WriteString(args)
		}
		return
	}
	if delta, _ := raw["delta"].(string); delta != "" {
		call.arguments.WriteString(delta)
	}
}

func (a *openAIResponsesAccumulator) toolCallForItem(item map[string]any, outputIndex int) *openAIResponsesToolCallAccum {
	itemID, _ := item["id"].(string)
	var call *openAIResponsesToolCallAccum
	if itemID != "" {
		call = a.toolCallsByItemID[itemID]
	}
	if call == nil {
		call = a.toolCallsByOutput[outputIndex]
	}
	if call == nil {
		call = &openAIResponsesToolCallAccum{itemID: itemID, outputID: outputIndex}
		a.toolCallOrder = append(a.toolCallOrder, call)
	}
	if itemID != "" {
		call.itemID = itemID
		a.toolCallsByItemID[itemID] = call
	}
	a.toolCallsByOutput[outputIndex] = call
	return call
}

func (a *openAIResponsesAccumulator) toolCallForEvent(raw map[string]any) *openAIResponsesToolCallAccum {
	itemID, _ := raw["item_id"].(string)
	if itemID != "" {
		if call := a.toolCallsByItemID[itemID]; call != nil {
			return call
		}
	}
	outputIndex := intFromAny(raw["output_index"])
	if call := a.toolCallsByOutput[outputIndex]; call != nil {
		return call
	}
	item := map[string]any{"id": itemID, "type": "function_call"}
	return a.toolCallForItem(item, outputIndex)
}

func (a *openAIResponsesAccumulator) updateMessageStartModel(model string) {
	if len(a.normalizedEvents) == 0 {
		return
	}
	msg, _ := a.normalizedEvents[0]["message"].(map[string]any)
	if msg != nil {
		msg["model"] = model
	}
}

func (a *openAIResponsesAccumulator) emitText(text string) {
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

func (a *openAIResponsesAccumulator) emitThinking(text string) {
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

func (a *openAIResponsesAccumulator) nextContentBlockIndex() int {
	index := a.nextBlockIndex
	a.nextBlockIndex++
	return index
}

func (a *openAIResponsesAccumulator) finish() {
	if a.thinkingStarted {
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{"type": "content_block_stop", "index": a.thinkingIndex})
	}
	if a.textStarted {
		a.normalizedEvents = append(a.normalizedEvents, map[string]any{"type": "content_block_stop", "index": a.textIndex})
	}
	a.emitToolCalls()
	if a.stopReason == "" {
		if len(a.toolCallOrder) > 0 {
			a.stopReason = "tool_use"
		} else {
			a.stopReason = "end_turn"
		}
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

func (a *openAIResponsesAccumulator) emitToolCalls() {
	for i, call := range a.toolCallOrder {
		if call == nil || call.name == "" {
			continue
		}
		if call.callID == "" {
			call.callID = fmt.Sprintf("call_%d", i)
		}
		index := a.nextContentBlockIndex()
		a.normalizedEvents = append(a.normalizedEvents,
			map[string]any{
				"type": "content_block_start", "index": index,
				"content_block": map[string]any{"type": "tool_use", "id": call.callID, "name": call.name, "input": map[string]any{}},
			},
			map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": call.arguments.String()},
			},
			map[string]any{"type": "content_block_stop", "index": index},
		)
	}
}

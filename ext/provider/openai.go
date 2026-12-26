package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"relay/internal/trace"
)

func openAIUsage(u map[string]any, inKey, outKey string) *trace.Usage {
	if u == nil {
		return nil
	}
	var cacheRead, cacheWrite int
	for _, detailKey := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d := asMap(u[detailKey]); d != nil {
			if v := intFromAny(d["cached_tokens"]); v > 0 && cacheRead == 0 {
				cacheRead = v
			}
			if v := intFromAny(d["cache_write_tokens"]); v > 0 && cacheWrite == 0 {
				cacheWrite = v
			}
			if v := intFromAny(d["cache_creation_tokens"]); v > 0 && cacheWrite == 0 {
				cacheWrite = v
			}
		}
	}
	if cacheRead == 0 {
		if v := intFromAny(u["prompt_cache_hit_tokens"]); v > 0 {
			cacheRead = v
		} else if v := intFromAny(u["cached_tokens"]); v > 0 {
			cacheRead = v
		}
	}
	if cacheWrite == 0 {
		if v := intFromAny(u["cache_write_tokens"]); v > 0 {
			cacheWrite = v
		} else if v := intFromAny(u["cache_creation_input_tokens"]); v > 0 {
			cacheWrite = v
		}
	}
	return &trace.Usage{
		Input:       intFromAny(u[inKey]),
		Output:      intFromAny(u[outKey]),
		CacheRead:   cacheRead,
		CacheWrite:  cacheWrite,
		TotalTokens: intFromAny(u["total_tokens"]),
	}
}

func appendOpenAITextBlocks(content []trace.Block, thinking, text string) []trace.Block {
	if thinking != "" {
		content = append(content, trace.Block{Type: trace.BlockThinking, Text: thinking})
	}
	if text != "" {
		content = append(content, trace.Block{Type: trace.BlockText, Text: text})
	}
	return content
}

func appendOpenAIToolUse(content []trace.Block, proto, statusKey, statusVal, id, name, args string) ([]trace.Block, error) {
	inp, err := parseArgsJSON(args)
	if err != nil {
		return nil, fmt.Errorf("%s tool %q (%s=%q): %w", proto, name, statusKey, statusVal, err)
	}
	return append(content, trace.Block{Type: trace.BlockToolUse, ID: id, Name: name, Input: inp}), nil
}

func decodeOpenAIJSON(proto string, r io.Reader) (map[string]any, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("%s JSON read: %w", proto, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("%s JSON decode: %w", proto, err)
	}
	if errObj, ok := doc["error"]; ok && errObj != nil {
		return nil, fmt.Errorf("%s error: %s", proto, string(body))
	}
	return doc, nil
}

func marshalToolInput(inp map[string]any) string {
	if inp == nil {
		inp = map[string]any{}
	}
	b, _ := json.Marshal(inp)
	return string(b)
}

func buildOpenAIUserContent(textParts []string, mediaParts []map[string]any, textType string) any {
	if len(mediaParts) > 0 {
		parts := make([]map[string]any, 0, len(mediaParts)+1)
		if len(textParts) > 0 {
			parts = append(parts, map[string]any{"type": textType, "text": strings.Join(textParts, "\n")})
		}
		return append(parts, mediaParts...)
	}
	if len(textParts) > 0 {
		return strings.Join(textParts, "\n")
	}
	return nil
}

func (c *Client) bearerHeaders() map[string]string {
	if k := c.apiKey(); k != "" {
		return map[string]string{"Authorization": "Bearer " + k}
	}
	return nil
}

func parseArgsJSON(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}, nil
	}
	var inp map[string]any
	if err := json.Unmarshal([]byte(trimmed), &inp); err != nil {
		return nil, fmt.Errorf("malformed tool_call arguments JSON: %w", err)
	}
	if inp == nil {
		return map[string]any{}, nil
	}
	return inp, nil
}

func extractReasoningDelta(m map[string]any) string {
	if rc, ok := m["reasoning_content"].(string); ok && rc != "" {
		return rc
	}
	if r, ok := m["reasoning"].(string); ok && r != "" {
		return r
	}
	return ""
}

func (c *Client) streamOpenAIChat(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	compat := ResolveCompat(c.cfg.Protocol, c.cfg.BaseURL, req.Model, c.cfg.Compat)

	var msgs []map[string]any
	if req.System != "" {
		sysRole := "system"
		if compat.SupportsDeveloperRole {
			sysRole = "developer"
		}
		msgs = append(msgs, map[string]any{"role": sysRole, "content": req.System})
	}
	for _, m := range req.Messages {
		if m.Role == "user" {
			var textParts []string
			var mediaParts []map[string]any
			for _, b := range m.Content {
				switch b.Type {
				case trace.BlockToolResult:
					msgs = append(msgs, map[string]any{
						"role":         "tool",
						"tool_call_id": normalizeOpenAIToolID(b.ToolUseID),
						"content":      formatOpenAIToolResult(b.Content, b.IsError),
					})
				case trace.BlockText:
					textParts = append(textParts, b.Text)
				case trace.BlockMedia:
					if strings.HasPrefix(b.MediaType, "image/") {
						mediaParts = append(mediaParts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": "data:" + b.MediaType + ";base64," + b.Data},
						})
					} else if strings.HasPrefix(b.MediaType, "audio/") {
						mediaParts = append(mediaParts, map[string]any{
							"type":        "input_audio",
							"input_audio": map[string]any{"data": b.Data, "format": strings.TrimPrefix(b.MediaType, "audio/")},
						})
					}
				}
			}
			if content := buildOpenAIUserContent(textParts, mediaParts, "text"); content != nil {
				msgs = append(msgs, map[string]any{"role": "user", "content": content})
			}
			continue
		}
		var thinkParts []string
		var textParts []string
		var toolCalls []map[string]any
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockThinking:
				if b.Text != "" {
					thinkParts = append(thinkParts, b.Text)
				}
			case trace.BlockText:
				textParts = append(textParts, b.Text)
			case trace.BlockToolUse:
				toolCalls = append(toolCalls, map[string]any{
					"id": normalizeOpenAIToolID(b.ID), "type": "function",
					"function": map[string]any{"name": b.Name, "arguments": marshalToolInput(b.Input)},
				})
			}
		}
		if len(textParts) == 0 && len(toolCalls) == 0 {
			continue
		}
		am := map[string]any{"role": "assistant", "content": strings.Join(textParts, "")}
		if compat.RequiresReasoningContent {
			if len(thinkParts) > 0 {
				am["reasoning_content"] = strings.Join(thinkParts, "")
			} else if len(toolCalls) > 0 {
				am["reasoning_content"] = ""
			}
		}
		if len(toolCalls) > 0 {
			am["tool_calls"] = toolCalls
		}
		msgs = append(msgs, am)
	}

	payload := map[string]any{
		"model": req.Model, "messages": msgs, "stream": true,
	}
	if compat.SupportsUsageInStreaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.Options.MaxTokens > 0 {
		maxField := compat.MaxTokensField
		if maxField == "" {
			maxField = "max_tokens"
		}
		payload[maxField] = req.Options.MaxTokens
	}
	if req.Options.Temperature != nil {
		payload["temperature"] = *req.Options.Temperature
	}
	if req.Options.TopP != nil {
		payload["top_p"] = *req.Options.TopP
	}
	if len(req.Options.StopSequences) > 0 {
		payload["stop"] = req.Options.StopSequences
	}
	if req.Options.Reasoning != nil {
		effort := strings.TrimSpace(req.Options.Reasoning.Effort)
		enabled := req.Options.Reasoning.Enabled || effort != "" || req.Options.Reasoning.BudgetTokens > 0
		if enabled {
			switch compat.ThinkingFormat {
			case "deepseek":
				payload["thinking"] = map[string]any{"type": "enabled"}
			case "qwen":
				payload["enable_thinking"] = true
				if req.Options.Reasoning.BudgetTokens > 0 {
					payload["thinking_budget"] = req.Options.Reasoning.BudgetTokens
				}
			case "openrouter":
				r := map[string]any{}
				if effort != "" {
					r["effort"] = effort
				} else if req.Options.Reasoning.BudgetTokens > 0 {
					r["max_tokens"] = req.Options.Reasoning.BudgetTokens
				}
				payload["reasoning"] = r
			default: // "openai"
				if effort != "" {
					payload["reasoning_effort"] = effort
				}
			}
		}
	}
	if pck := c.resolvedPromptCacheKey(compat, req); pck != "" {
		payload["prompt_cache_key"] = pck
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type":     "function",
				"function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Parameters},
			})
		}
		payload["tools"] = tools
	}

	resp, err := c.doStreamPost(ctx, "/v1/chat/completions", payload, c.bearerHeaders())
	if err != nil {
		return ActionResult{}, err
	}
	defer resp.Body.Close()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return parseOpenAIChatJSON(resp.Body, onDelta)
	}

	var result ActionResult
	var textBuf, thinkBuf strings.Builder
	type pendingCall struct{ id, name, args string }
	calls := make(map[int]*pendingCall)
	sawDone := false

	err = readSSEWithIdleTimeout(ctx, resp.Body, c.streamIdleTimeout(req), func(_ string, data string) error {
		if data == "[DONE]" {
			sawDone = true
			return nil
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("openai_chat SSE JSON: %w", err)
		}
		if id, ok := chunk["id"].(string); ok && id != "" {
			if result.Opaque == nil {
				result.Opaque = map[string]string{}
			}
			result.Opaque["response_id"] = id
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			result.Usage = openAIUsage(u, "prompt_tokens", "completion_tokens")
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			return nil
		}
		ch0, _ := choices[0].(map[string]any)
		if fr, ok := ch0["finish_reason"].(string); ok && fr != "" {
			result.StopReason = fr
		}
		delta, _ := ch0["delta"].(map[string]any)
		if rc := extractReasoningDelta(delta); rc != "" {
			thinkBuf.WriteString(rc)
			emitDelta(onDelta, 0, trace.BlockThinking, rc)
		}
		if txt, ok := delta["content"].(string); ok && txt != "" {
			textBuf.WriteString(txt)
			emitDelta(onDelta, 1, trace.BlockText, txt)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, rawTC := range tcs {
				tc, _ := rawTC.(map[string]any)
				idx := intFromAny(tc["index"])
				pc := calls[idx]
				if pc == nil {
					pc = &pendingCall{}
					calls[idx] = pc
				}
				if id, ok := tc["id"].(string); ok && id != "" {
					pc.id = id
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					nameChunk, _ := fn["name"].(string)
					argsChunk, _ := fn["arguments"].(string)
					if nameChunk != "" {
						pc.name += nameChunk
					}
					if argsChunk != "" {
						pc.args += argsChunk
					}
					if nameChunk != "" || argsChunk != "" {
						emitToolDelta(onDelta, idx, pc.id, pc.name, argsChunk)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !sawDone {
		return ActionResult{}, fmt.Errorf("openai_chat stream ended prematurely: %w", io.ErrUnexpectedEOF)
	}

	result.Content = appendOpenAITextBlocks(result.Content, thinkBuf.String(), textBuf.String())
	callIdxs := make([]int, 0, len(calls))
	for i := range calls {
		callIdxs = append(callIdxs, i)
	}
	sort.Ints(callIdxs)
	for _, i := range callIdxs {
		pc := calls[i]
		if result.Content, err = appendOpenAIToolUse(result.Content, "openai_chat", "finish_reason", result.StopReason, pc.id, pc.name, pc.args); err != nil {
			return ActionResult{}, err
		}
	}
	return result, nil
}

func (c *Client) streamOpenAIResponses(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	compat := ResolveCompat(c.cfg.Protocol, c.cfg.BaseURL, req.Model, c.cfg.Compat)

	var inputItems []map[string]any
	for _, m := range req.Messages {
		if m.Role == "user" {
			var textParts []string
			var mediaParts []map[string]any
			for _, b := range m.Content {
				switch b.Type {
				case trace.BlockToolResult:
					inputItems = append(inputItems, map[string]any{
						"type":    "function_call_output",
						"call_id": normalizeOpenAIToolID(b.ToolUseID),
						"output":  formatOpenAIToolResult(b.Content, b.IsError),
					})
				case trace.BlockText:
					textParts = append(textParts, b.Text)
				case trace.BlockMedia:
					if strings.HasPrefix(b.MediaType, "image/") {
						mediaParts = append(mediaParts, map[string]any{"type": "input_image", "image_url": "data:" + b.MediaType + ";base64," + b.Data})
					} else {
						mediaParts = append(mediaParts, map[string]any{"type": "input_file", "file_data": "data:" + b.MediaType + ";base64," + b.Data, "filename": b.Label})
					}
				}
			}
			if content := buildOpenAIUserContent(textParts, mediaParts, "input_text"); content != nil {
				inputItems = append(inputItems, map[string]any{"type": "message", "role": "user", "content": content})
			}
			continue
		}
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockText:
				inputItems = append(inputItems, map[string]any{"type": "message", "role": "assistant", "content": b.Text})
			case trace.BlockToolUse:
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   normalizeOpenAIToolID(b.ID),
					"name":      b.Name,
					"arguments": marshalToolInput(b.Input),
				})
			}
		}
	}

	payload := map[string]any{"model": req.Model, "input": inputItems, "stream": true}
	if req.System != "" {
		payload["instructions"] = req.System
	}
	if req.Options.MaxTokens > 0 {
		payload["max_output_tokens"] = req.Options.MaxTokens
	}
	if req.Options.Temperature != nil {
		payload["temperature"] = *req.Options.Temperature
	}
	if req.Options.Reasoning != nil && req.Options.Reasoning.Effort != "" {
		payload["reasoning"] = map[string]any{"effort": req.Options.Reasoning.Effort}
	}
	if pck := c.resolvedPromptCacheKey(compat, req); pck != "" {
		payload["prompt_cache_key"] = pck
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Parameters})
		}
		payload["tools"] = tools
	}

	resp, err := c.doStreamPost(ctx, "/v1/responses", payload, c.bearerHeaders())
	if err != nil {
		return ActionResult{}, err
	}
	defer resp.Body.Close()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return parseOpenAIResponsesJSON(resp.Body, onDelta)
	}

	var result ActionResult
	var textBuf, thinkBuf strings.Builder
	type pendingFC struct{ callID, name, args string }
	fcs := make(map[string]*pendingFC)
	fcIdx := make(map[string]int)
	var fcOrder []string
	sawCompleted := false

	upsertFC := func(item map[string]any) *pendingFC {
		itemID, _ := item["id"].(string)
		callID, _ := item["call_id"].(string)
		if itemID == "" {
			itemID = callID
		}
		fc := fcs[itemID]
		if fc == nil {
			fc = &pendingFC{}
			fcs[itemID] = fc
			fcIdx[itemID] = len(fcOrder)
			fcOrder = append(fcOrder, itemID)
		}
		if callID != "" {
			fc.callID = callID
		}
		if name, _ := item["name"].(string); name != "" {
			fc.name = name
		}
		if args, _ := item["arguments"].(string); args != "" {
			fc.args = args
		}
		return fc
	}

	err = readSSEWithIdleTimeout(ctx, resp.Body, c.streamIdleTimeout(req), func(evType, data string) error {
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return fmt.Errorf("openai_responses SSE JSON: %w", err)
		}
		t, _ := ev["type"].(string)
		if t == "" {
			t = evType
		}
		switch t {
		case "response.output_text.delta":
			d, _ := ev["delta"].(string)
			textBuf.WriteString(d)
			emitDelta(onDelta, 1, trace.BlockText, d)
		case "response.reasoning_summary_text.delta":
			d, _ := ev["delta"].(string)
			thinkBuf.WriteString(d)
			emitDelta(onDelta, 0, trace.BlockThinking, d)
		case "response.output_item.added", "response.output_item.done":
			if item, ok := ev["item"].(map[string]any); ok && item["type"] == "function_call" {
				fc := upsertFC(item)
				itemID, _ := item["id"].(string)
				if itemID == "" {
					itemID = fc.callID
				}
				if t == "response.output_item.added" {
					emitToolDelta(onDelta, fcIdx[itemID], fc.callID, fc.name, "")
				}
			}
		case "response.function_call_arguments.delta":
			itemID, _ := ev["item_id"].(string)
			if fc := fcs[itemID]; fc != nil {
				d, _ := ev["delta"].(string)
				fc.args += d
				if d != "" {
					emitToolDelta(onDelta, fcIdx[itemID], fc.callID, fc.name, d)
				}
			}
		case "response.completed":
			sawCompleted = true
			if r, ok := ev["response"].(map[string]any); ok {
				if id, _ := r["id"].(string); id != "" {
					if result.Opaque == nil {
						result.Opaque = map[string]string{}
					}
					result.Opaque["response_id"] = id
				}
				result.StopReason, _ = r["status"].(string)
				if u, ok := r["usage"].(map[string]any); ok {
					result.Usage = openAIUsage(u, "input_tokens", "output_tokens")
				}
			}
		case "error", "response.failed":
			return fmt.Errorf("openai_responses error: %s", data)
		}
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !sawCompleted {
		return ActionResult{}, fmt.Errorf("openai_responses stream ended prematurely: %w", io.ErrUnexpectedEOF)
	}

	result.Content = appendOpenAITextBlocks(result.Content, thinkBuf.String(), textBuf.String())
	for _, itemID := range fcOrder {
		fc := fcs[itemID]
		if result.Content, err = appendOpenAIToolUse(result.Content, "openai_responses", "status", result.StopReason, fc.callID, fc.name, fc.args); err != nil {
			return ActionResult{}, err
		}
	}
	return result, nil
}

func parseOpenAIChatJSON(r io.Reader, onDelta func(Delta)) (ActionResult, error) {
	doc, err := decodeOpenAIJSON("openai_chat", r)
	if err != nil {
		return ActionResult{}, err
	}
	result := ActionResult{Usage: openAIUsage(asMap(doc["usage"]), "prompt_tokens", "completion_tokens")}
	if id, _ := doc["id"].(string); id != "" {
		if result.Opaque == nil {
			result.Opaque = map[string]string{}
		}
		result.Opaque["response_id"] = id
	}
	choices, _ := doc["choices"].([]any)
	if len(choices) == 0 {
		return result, nil
	}
	ch0 := asMap(choices[0])
	result.StopReason, _ = ch0["finish_reason"].(string)
	msg := asMap(ch0["message"])
	rc := extractReasoningDelta(msg)
	txt, _ := msg["content"].(string)
	emitDelta(onDelta, 0, trace.BlockThinking, rc)
	emitDelta(onDelta, 1, trace.BlockText, txt)
	result.Content = appendOpenAITextBlocks(result.Content, rc, txt)
	if tcs, ok := msg["tool_calls"].([]any); ok {
		for idx, rawTC := range tcs {
			tc := asMap(rawTC)
			id, _ := tc["id"].(string)
			fn := asMap(tc["function"])
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			emitToolDelta(onDelta, idx, id, name, args)
			if result.Content, err = appendOpenAIToolUse(result.Content, "openai_chat", "finish_reason", result.StopReason, id, name, args); err != nil {
				return ActionResult{}, err
			}
		}
	}
	return result, nil
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func parseOpenAIResponsesJSON(r io.Reader, onDelta func(Delta)) (ActionResult, error) {
	doc, err := decodeOpenAIJSON("openai_responses", r)
	if err != nil {
		return ActionResult{}, err
	}
	result := ActionResult{Usage: openAIUsage(asMap(doc["usage"]), "input_tokens", "output_tokens")}
	if id, _ := doc["id"].(string); id != "" {
		if result.Opaque == nil {
			result.Opaque = map[string]string{}
		}
		result.Opaque["response_id"] = id
	}
	result.StopReason, _ = doc["status"].(string)
	items, _ := doc["output"].([]any)
	fcIdx := 0
	for _, rawItem := range items {
		item := asMap(rawItem)
		switch item["type"] {
		case "message":
			contents, _ := item["content"].([]any)
			for _, rawC := range contents {
				if txt, _ := asMap(rawC)["text"].(string); txt != "" {
					emitDelta(onDelta, 1, trace.BlockText, txt)
					result.Content = append(result.Content, trace.Block{Type: trace.BlockText, Text: txt})
				}
			}
		case "function_call":
			callID, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			args, _ := item["arguments"].(string)
			emitToolDelta(onDelta, fcIdx, callID, name, args)
			fcIdx++
			if result.Content, err = appendOpenAIToolUse(result.Content, "openai_responses", "status", result.StopReason, callID, name, args); err != nil {
				return ActionResult{}, err
			}
		}
	}
	return result, nil
}

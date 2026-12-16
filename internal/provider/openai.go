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

func (c *Client) streamOpenAIChat(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	var msgs []map[string]any
	if req.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
	}
	for _, m := range req.Messages {
		if m.Role == "user" {
			var textParts []string
			var mediaParts []map[string]any
			for _, b := range m.Content {
				switch b.Type {
				case trace.BlockToolResult:
					msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": b.ToolUseID, "content": b.Content})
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
			if len(mediaParts) > 0 {
				parts := make([]map[string]any, 0, len(mediaParts)+1)
				if len(textParts) > 0 {
					parts = append(parts, map[string]any{"type": "text", "text": strings.Join(textParts, "\n")})
				}
				parts = append(parts, mediaParts...)
				msgs = append(msgs, map[string]any{"role": "user", "content": parts})
			} else if len(textParts) > 0 {
				msgs = append(msgs, map[string]any{"role": "user", "content": strings.Join(textParts, "\n")})
			}
			continue
		}
		var textParts []string
		var toolCalls []map[string]any
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockText:
				textParts = append(textParts, b.Text)
			case trace.BlockToolUse:
				inp := b.Input
				if inp == nil {
					inp = map[string]any{}
				}
				argBytes, _ := json.Marshal(inp)
				toolCalls = append(toolCalls, map[string]any{
					"id": b.ID, "type": "function",
					"function": map[string]any{"name": b.Name, "arguments": string(argBytes)},
				})
			}
		}
		if len(textParts) == 0 && len(toolCalls) == 0 {
			continue
		}
		am := map[string]any{"role": "assistant", "content": strings.Join(textParts, "")}
		if len(toolCalls) > 0 {
			am["tool_calls"] = toolCalls
		}
		msgs = append(msgs, am)
	}

	payload := map[string]any{
		"model": req.Model, "messages": msgs, "stream": true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if req.Options.MaxTokens > 0 {
		payload["max_tokens"] = req.Options.MaxTokens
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

	err = readSSE(resp.Body, func(_ string, data string) error {
		if data == "[DONE]" {
			sawDone = true
			return nil
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("openai_chat SSE JSON: %w", err)
		}
		if id, ok := chunk["id"].(string); ok && id != "" {
			result.ResponseID = id
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			result.Usage = &trace.Usage{
				Input: intFromAny(u["prompt_tokens"]), Output: intFromAny(u["completion_tokens"]), TotalTokens: intFromAny(u["total_tokens"]),
			}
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
		if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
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

	if thinkBuf.Len() > 0 {
		result.Content = append(result.Content, trace.Block{Type: trace.BlockThinking, Text: thinkBuf.String()})
	}
	if textBuf.Len() > 0 {
		result.Content = append(result.Content, trace.Block{Type: trace.BlockText, Text: textBuf.String()})
	}
	callIdxs := make([]int, 0, len(calls))
	for i := range calls {
		callIdxs = append(callIdxs, i)
	}
	sort.Ints(callIdxs)
	for _, i := range callIdxs {
		pc := calls[i]
		inp, err := parseArgsJSON(pc.args)
		if err != nil {
			return ActionResult{}, fmt.Errorf("openai_chat tool %q (finish_reason=%q): %w", pc.name, result.StopReason, err)
		}
		result.Content = append(result.Content, trace.Block{
			Type: trace.BlockToolUse, ID: pc.id, Name: pc.name, Input: inp,
		})
	}
	return result, nil
}

func (c *Client) streamOpenAIResponses(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	var inputItems []map[string]any
	for _, m := range req.Messages {
		if m.Role == "user" {
			var textParts []string
			var mediaParts []map[string]any
			for _, b := range m.Content {
				switch b.Type {
				case trace.BlockToolResult:
					inputItems = append(inputItems, map[string]any{"type": "function_call_output", "call_id": b.ToolUseID, "output": b.Content})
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
			if len(mediaParts) > 0 {
				parts := make([]map[string]any, 0, len(mediaParts)+1)
				if len(textParts) > 0 {
					parts = append(parts, map[string]any{"type": "input_text", "text": strings.Join(textParts, "\n")})
				}
				parts = append(parts, mediaParts...)
				inputItems = append(inputItems, map[string]any{"type": "message", "role": "user", "content": parts})
			} else if len(textParts) > 0 {
				inputItems = append(inputItems, map[string]any{"type": "message", "role": "user", "content": strings.Join(textParts, "\n")})
			}
			continue
		}
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockText:
				inputItems = append(inputItems, map[string]any{"type": "message", "role": "assistant", "content": b.Text})
			case trace.BlockToolUse:
				inp := b.Input
				if inp == nil {
					inp = map[string]any{}
				}
				argBytes, _ := json.Marshal(inp)
				inputItems = append(inputItems, map[string]any{"type": "function_call", "call_id": b.ID, "name": b.Name, "arguments": string(argBytes)})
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

	err = readSSE(resp.Body, func(evType, data string) error {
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
				result.ResponseID, _ = r["id"].(string)
				result.StopReason, _ = r["status"].(string)
				if u, ok := r["usage"].(map[string]any); ok {
					result.Usage = &trace.Usage{
						Input: intFromAny(u["input_tokens"]), Output: intFromAny(u["output_tokens"]), TotalTokens: intFromAny(u["total_tokens"]),
					}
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

	if thinkBuf.Len() > 0 {
		result.Content = append(result.Content, trace.Block{Type: trace.BlockThinking, Text: thinkBuf.String()})
	}
	if textBuf.Len() > 0 {
		result.Content = append(result.Content, trace.Block{Type: trace.BlockText, Text: textBuf.String()})
	}
	for _, itemID := range fcOrder {
		fc := fcs[itemID]
		inp, err := parseArgsJSON(fc.args)
		if err != nil {
			return ActionResult{}, fmt.Errorf("openai_responses tool %q (status=%q): %w", fc.name, result.StopReason, err)
		}
		result.Content = append(result.Content, trace.Block{
			Type: trace.BlockToolUse, ID: fc.callID, Name: fc.name, Input: inp,
		})
	}
	return result, nil
}

func parseOpenAIChatJSON(r io.Reader, onDelta func(Delta)) (ActionResult, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return ActionResult{}, fmt.Errorf("openai_chat JSON read: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return ActionResult{}, fmt.Errorf("openai_chat JSON decode: %w", err)
	}
	if errObj, ok := doc["error"]; ok && errObj != nil {
		return ActionResult{}, fmt.Errorf("openai_chat error: %s", string(body))
	}
	var result ActionResult
	if id, ok := doc["id"].(string); ok {
		result.ResponseID = id
	}
	if u, ok := doc["usage"].(map[string]any); ok {
		result.Usage = &trace.Usage{
			Input: intFromAny(u["prompt_tokens"]), Output: intFromAny(u["completion_tokens"]), TotalTokens: intFromAny(u["total_tokens"]),
		}
	}
	choices, _ := doc["choices"].([]any)
	if len(choices) == 0 {
		return result, nil
	}
	ch0, _ := choices[0].(map[string]any)
	if fr, ok := ch0["finish_reason"].(string); ok {
		result.StopReason = fr
	}
	msg, _ := ch0["message"].(map[string]any)
	if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
		emitDelta(onDelta, 0, trace.BlockThinking, rc)
		result.Content = append(result.Content, trace.Block{Type: trace.BlockThinking, Text: rc})
	}
	if txt, ok := msg["content"].(string); ok && txt != "" {
		emitDelta(onDelta, 1, trace.BlockText, txt)
		result.Content = append(result.Content, trace.Block{Type: trace.BlockText, Text: txt})
	}
	if tcs, ok := msg["tool_calls"].([]any); ok {
		for idx, rawTC := range tcs {
			tc, _ := rawTC.(map[string]any)
			id, _ := tc["id"].(string)
			fn, _ := tc["function"].(map[string]any)
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			emitToolDelta(onDelta, idx, id, name, args)
			inp, err := parseArgsJSON(args)
			if err != nil {
				return ActionResult{}, fmt.Errorf("openai_chat tool %q (finish_reason=%q): %w", name, result.StopReason, err)
			}
			result.Content = append(result.Content, trace.Block{
				Type: trace.BlockToolUse, ID: id, Name: name, Input: inp,
			})
		}
	}
	return result, nil
}

func parseOpenAIResponsesJSON(r io.Reader, onDelta func(Delta)) (ActionResult, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return ActionResult{}, fmt.Errorf("openai_responses JSON read: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return ActionResult{}, fmt.Errorf("openai_responses JSON decode: %w", err)
	}
	if errObj, ok := doc["error"]; ok && errObj != nil {
		return ActionResult{}, fmt.Errorf("openai_responses error: %s", string(body))
	}
	var result ActionResult
	result.ResponseID, _ = doc["id"].(string)
	result.StopReason, _ = doc["status"].(string)
	if u, ok := doc["usage"].(map[string]any); ok {
		result.Usage = &trace.Usage{
			Input: intFromAny(u["input_tokens"]), Output: intFromAny(u["output_tokens"]), TotalTokens: intFromAny(u["total_tokens"]),
		}
	}
	items, _ := doc["output"].([]any)
	fcIdx := 0
	for _, rawItem := range items {
		item, _ := rawItem.(map[string]any)
		switch item["type"] {
		case "message":
			contents, _ := item["content"].([]any)
			for _, rawC := range contents {
				c, _ := rawC.(map[string]any)
				if txt, ok := c["text"].(string); ok && txt != "" {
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
			inp, err := parseArgsJSON(args)
			if err != nil {
				return ActionResult{}, fmt.Errorf("openai_responses tool %q (status=%q): %w", name, result.StopReason, err)
			}
			result.Content = append(result.Content, trace.Block{
				Type: trace.BlockToolUse, ID: callID, Name: name, Input: inp,
			})
		}
	}
	return result, nil
}

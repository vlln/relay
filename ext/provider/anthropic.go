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

func (c *Client) streamAnthropic(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	compat := ResolveCompat(ProtocolAnthropic, c.cfg.BaseURL, req.Model, c.cfg.Compat)
	maxTokens := req.Options.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		blocks := make([]map[string]any, 0, len(m.Content))
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockText:
				blocks = append(blocks, map[string]any{"type": "text", "text": b.Text})
			case trace.BlockThinking:
				// Anthropic requires a valid cryptographic signature on thinking blocks;
				// omit unsigned thinking blocks (e.g. stripped during relay fork).
				sig := b.Opaque["signature"]
				if sig == "" {
					continue
				}
				blocks = append(blocks, map[string]any{"type": "thinking", "thinking": b.Text, "signature": sig})
			case trace.BlockToolUse:
				inp := b.Input
				if inp == nil {
					inp = map[string]any{}
				}
				blocks = append(blocks, map[string]any{"type": "tool_use", "id": normalizeAnthropicToolID(b.ID), "name": b.Name, "input": inp})
			case trace.BlockToolResult:
				blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": normalizeAnthropicToolID(b.ToolUseID), "content": b.Content, "is_error": b.IsError})
			case trace.BlockMedia:
				kind := "document"
				if strings.HasPrefix(b.MediaType, "image/") {
					kind = "image"
				}
				blocks = append(blocks, map[string]any{
					"type": kind,
					"source": map[string]any{
						"type":       "base64",
						"media_type": b.MediaType,
						"data":       b.Data,
					},
				})
			}
		}
		if len(blocks) == 0 {
			continue
		}
		msgs = append(msgs, map[string]any{"role": m.Role, "content": blocks})
	}

	if compat.PromptCaching {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i]["role"] == "user" {
				if blks, ok := msgs[i]["content"].([]map[string]any); ok && len(blks) > 0 {
					blks[len(blks)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
				}
				break
			}
		}
	}

	payload := map[string]any{"model": req.Model, "max_tokens": maxTokens, "messages": msgs, "stream": true}
	if req.System != "" {
		if compat.PromptCaching {
			payload["system"] = []map[string]any{{
				"type":          "text",
				"text":          req.System,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}
		} else {
			payload["system"] = req.System
		}
	}
	thinkingEnabled := req.Options.Reasoning != nil && req.Options.Reasoning.Enabled && req.Options.Reasoning.BudgetTokens > 0
	if thinkingEnabled {
		payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": req.Options.Reasoning.BudgetTokens}
	}
	// Anthropic rejects non-1 temperature when extended thinking is enabled.
	if req.Options.Temperature != nil && !thinkingEnabled {
		payload["temperature"] = *req.Options.Temperature
	}
	if req.Options.TopP != nil {
		payload["top_p"] = *req.Options.TopP
	}
	if len(req.Options.StopSequences) > 0 {
		payload["stop_sequences"] = req.Options.StopSequences
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Parameters
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": schema})
		}
		if compat.PromptCaching && compat.SupportsCacheControlOnTools && len(tools) > 0 {
			tools[len(tools)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		payload["tools"] = tools
	}

	resp, err := c.doStreamPost(ctx, "/v1/messages", payload, map[string]string{
		"x-api-key": c.apiKey(), "anthropic-version": "2023-06-01",
	})
	if err != nil {
		return ActionResult{}, err
	}
	defer resp.Body.Close()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return parseAnthropicJSON(resp.Body, onDelta)
	}

	var result ActionResult
	var usage trace.Usage
	var hasUsage, sawStop bool
	blocks := make(map[int]*trace.Block)
	jsonBufs := make(map[int]string)

	err = readSSEWithIdleTimeout(ctx, resp.Body, c.streamIdleTimeout(req), func(_, data string) error {
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return fmt.Errorf("anthropic SSE JSON: %w", err)
		}
		switch t, _ := ev["type"].(string); t {
		case "message_start":
			if msg, ok := ev["message"].(map[string]any); ok {
				if id, _ := msg["id"].(string); id != "" {
					if result.Opaque == nil {
						result.Opaque = map[string]string{}
					}
					result.Opaque["response_id"] = id
				}
				if u, ok := msg["usage"].(map[string]any); ok {
					usage.Input, usage.CacheRead, usage.CacheWrite = intFromAny(u["input_tokens"]), intFromAny(u["cache_read_input_tokens"]), intFromAny(u["cache_creation_input_tokens"])
					hasUsage = true
				}
			}
		case "content_block_start":
			idx := intFromAny(ev["index"])
			cb, _ := ev["content_block"].(map[string]any)
			bt, _ := cb["type"].(string)
			b := &trace.Block{Type: bt}
			switch bt {
			case "text":
				b.Text, _ = cb["text"].(string)
			case "thinking":
				b.Text, _ = cb["thinking"].(string)
			case "tool_use":
				b.ID, _ = cb["id"].(string)
				b.Name, _ = cb["name"].(string)
				emitToolDelta(onDelta, idx, b.ID, b.Name, "")
			}
			blocks[idx] = b
		case "content_block_delta":
			idx := intFromAny(ev["index"])
			b := blocks[idx]
			if b == nil {
				return nil
			}
			d, _ := ev["delta"].(map[string]any)
			switch dt, _ := d["type"].(string); dt {
			case "text_delta":
				txt, _ := d["text"].(string)
				b.Text += txt
				emitDelta(onDelta, idx, trace.BlockText, txt)
			case "thinking_delta":
				txt, _ := d["thinking"].(string)
				b.Text += txt
				emitDelta(onDelta, idx, trace.BlockThinking, txt)
			case "signature_delta":
				sig, _ := d["signature"].(string)
				if b.Opaque == nil {
					b.Opaque = map[string]string{}
				}
				b.Opaque["signature"] += sig
			case "input_json_delta":
				pj, _ := d["partial_json"].(string)
				jsonBufs[idx] += pj
				if pj != "" {
					emitToolDelta(onDelta, idx, b.ID, b.Name, pj)
				}
			}
		case "message_delta":
			if d, ok := ev["delta"].(map[string]any); ok {
				if sr, ok := d["stop_reason"].(string); ok && sr != "" {
					result.StopReason = sr
				}
			}
			if u, ok := ev["usage"].(map[string]any); ok {
				usage.Output = intFromAny(u["output_tokens"])
				hasUsage = true
			}
		case "message_stop":
			sawStop = true
		case "error":
			return fmt.Errorf("anthropic stream error: %s", data)
		}
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !sawStop {
		return ActionResult{}, fmt.Errorf("anthropic stream ended prematurely: %w", io.ErrUnexpectedEOF)
	}
	idxs := make([]int, 0, len(blocks))
	for i := range blocks {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for _, i := range idxs {
		b := blocks[i]
		if b.Type == trace.BlockToolUse {
			inp, err := parseArgsJSON(jsonBufs[i])
			if err != nil {
				return ActionResult{}, fmt.Errorf("anthropic tool %q (stop_reason=%q): %w", b.Name, result.StopReason, err)
			}
			b.Input = inp
		}
		result.Content = append(result.Content, *b)
	}
	if hasUsage {
		usage.TotalTokens = usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
		result.Usage = &usage
	}
	return result, nil
}

func parseAnthropicJSON(r io.Reader, onDelta func(Delta)) (ActionResult, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return ActionResult{}, fmt.Errorf("anthropic JSON read: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return ActionResult{}, fmt.Errorf("anthropic JSON decode: %w", err)
	}
	if t, _ := doc["type"].(string); t == "error" {
		return ActionResult{}, fmt.Errorf("anthropic error: %s", string(body))
	}
	var result ActionResult
	if id, _ := doc["id"].(string); id != "" {
		result.Opaque = map[string]string{"response_id": id}
	}
	if sr, _ := doc["stop_reason"].(string); sr != "" {
		result.StopReason = sr
	}
	if u, ok := doc["usage"].(map[string]any); ok {
		usage := trace.Usage{
			Input:      intFromAny(u["input_tokens"]),
			Output:     intFromAny(u["output_tokens"]),
			CacheRead:  intFromAny(u["cache_read_input_tokens"]),
			CacheWrite: intFromAny(u["cache_creation_input_tokens"]),
		}
		usage.TotalTokens = usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
		result.Usage = &usage
	}
	rawBlocks, _ := doc["content"].([]any)
	for idx, raw := range rawBlocks {
		cb, _ := raw.(map[string]any)
		bt, _ := cb["type"].(string)
		switch bt {
		case "text":
			txt, _ := cb["text"].(string)
			emitDelta(onDelta, idx, trace.BlockText, txt)
			result.Content = append(result.Content, trace.Block{Type: trace.BlockText, Text: txt})
		case "thinking":
			txt, _ := cb["thinking"].(string)
			emitDelta(onDelta, idx, trace.BlockThinking, txt)
			b := trace.Block{Type: trace.BlockThinking, Text: txt}
			if sig, _ := cb["signature"].(string); sig != "" {
				b.Opaque = map[string]string{"signature": sig}
			}
			result.Content = append(result.Content, b)
		case "tool_use":
			id, _ := cb["id"].(string)
			name, _ := cb["name"].(string)
			inp, _ := cb["input"].(map[string]any)
			if inp == nil {
				inp = map[string]any{}
			}
			emitToolDelta(onDelta, idx, id, name, marshalToolInput(inp))
			result.Content = append(result.Content, trace.Block{Type: trace.BlockToolUse, ID: id, Name: name, Input: inp})
		}
	}
	return result, nil
}

func intFromAny(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"relay/internal/trace"
)

func geminiUsage(u map[string]any) *trace.Usage {
	if u == nil {
		return nil
	}
	in := intFromAny(u["promptTokenCount"])
	out := intFromAny(u["candidatesTokenCount"]) + intFromAny(u["thoughtsTokenCount"])
	cacheRead := intFromAny(u["cachedContentTokenCount"])
	total := intFromAny(u["totalTokenCount"])
	if total == 0 {
		total = in + out
	}
	return &trace.Usage{
		Input:       in,
		Output:      out,
		CacheRead:   cacheRead,
		TotalTokens: total,
	}
}

func extractThoughtSignature(part map[string]any) string {
	if s, ok := part["thoughtSignature"].(string); ok && s != "" {
		return s
	}
	if s, ok := part["thought_signature"].(string); ok && s != "" {
		return s
	}
	return ""
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func (c *Client) streamGoogleGenAI(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	toolIDToName := make(map[string]string)
	var contents []map[string]any

	for _, m := range req.Messages {
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		var parts []map[string]any
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockThinking:
				if b.Text != "" || b.Opaque["thought_signature"] != "" {
					p := map[string]any{"thought": true, "text": b.Text}
					if sig := b.Opaque["thought_signature"]; sig != "" {
						p["thoughtSignature"] = sig
					}
					parts = append(parts, p)
				}
			case trace.BlockText:
				if b.Text != "" {
					p := map[string]any{"text": b.Text}
					if sig := b.Opaque["thought_signature"]; sig != "" {
						p["thoughtSignature"] = sig
					}
					parts = append(parts, p)
				}
			case trace.BlockMedia:
				if b.MediaType != "" && b.Data != "" {
					parts = append(parts, map[string]any{
						"inlineData": map[string]any{
							"mimeType": b.MediaType,
							"data":     b.Data,
						},
					})
				}
			case trace.BlockToolUse:
				if b.ID != "" && b.Name != "" {
					toolIDToName[b.ID] = b.Name
				}
				fc := map[string]any{
					"name": b.Name,
					"args": nonNilMap(b.Input),
				}
				if b.ID != "" {
					fc["id"] = b.ID
				}
				p := map[string]any{"functionCall": fc}
				if sig := b.Opaque["thought_signature"]; sig != "" {
					p["thoughtSignature"] = sig
				}
				parts = append(parts, p)
			case trace.BlockToolResult:
				fnName := toolIDToName[b.ToolUseID]
				if fnName == "" {
					fnName = strings.TrimSpace(b.Label)
				}
				if fnName == "" {
					fnName = "tool"
				}
				respPayload := map[string]any{"output": b.Content}
				if b.IsError {
					respPayload = map[string]any{"error": b.Content}
				}
				fr := map[string]any{
					"name":     fnName,
					"response": respPayload,
				}
				if b.ToolUseID != "" {
					fr["id"] = b.ToolUseID
				}
				parts = append(parts, map[string]any{"functionResponse": fr})
			}
		}
		if len(parts) > 0 {
			contents = append(contents, map[string]any{"role": role, "parts": parts})
		}
	}

	payload := map[string]any{
		"contents": contents,
	}
	if req.System != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": req.System}},
		}
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			d := map[string]any{
				"name":        t.Name,
				"description": t.Description,
			}
			if t.Parameters != nil {
				d["parameters"] = t.Parameters
			}
			decls = append(decls, d)
		}
		payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}

	genCfg := map[string]any{}
	if req.Options.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = req.Options.MaxTokens
	}
	if req.Options.Temperature != nil {
		genCfg["temperature"] = *req.Options.Temperature
	}
	if req.Options.TopP != nil {
		genCfg["topP"] = *req.Options.TopP
	}
	if len(req.Options.StopSequences) > 0 {
		genCfg["stopSequences"] = req.Options.StopSequences
	}
	if req.Options.Reasoning != nil && (req.Options.Reasoning.Enabled || req.Options.Reasoning.BudgetTokens > 0 || strings.TrimSpace(req.Options.Reasoning.Effort) != "") {
		tc := map[string]any{"includeThoughts": true}
		if req.Options.Reasoning.BudgetTokens > 0 {
			tc["thinkingBudget"] = req.Options.Reasoning.BudgetTokens
		}
		genCfg["thinkingConfig"] = tc
	}
	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}

	modelID := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	endpoint := "/v1beta/models/" + url.PathEscape(modelID) + ":streamGenerateContent?alt=sse"
	headers := map[string]string{}
	if k := c.apiKey(); k != "" {
		headers["x-goog-api-key"] = k
	}

	resp, err := c.doStreamPost(ctx, endpoint, payload, headers)
	if err != nil {
		return ActionResult{}, err
	}
	defer resp.Body.Close()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return parseGoogleGenAIJSON(resp.Body, onDelta)
	}

	var acc geminiAccumulator
	err = readSSEWithIdleTimeout(ctx, resp.Body, c.streamIdleTimeout(req), func(_ string, data string) error {
		if strings.TrimSpace(data) == "" || data == "[DONE]" {
			return nil
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("google_genai SSE JSON: %w", err)
		}
		return acc.ingest(chunk, onDelta)
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !acc.sawChunk {
		return ActionResult{}, fmt.Errorf("google_genai stream ended prematurely: %w", io.ErrUnexpectedEOF)
	}
	return acc.finish(), nil
}

type geminiAccumulator struct {
	result   ActionResult
	thinkBuf strings.Builder
	thinkSig string
	textBuf  strings.Builder
	textSig  string
	tools    []trace.Block
	sawChunk bool
}

func (a *geminiAccumulator) ingest(chunk map[string]any, onDelta func(Delta)) error {
	if errObj, ok := chunk["error"]; ok && errObj != nil {
		b, _ := json.Marshal(errObj)
		return fmt.Errorf("google_genai error: %s", string(b))
	}
	a.sawChunk = true
	if id, ok := chunk["responseId"].(string); ok && id != "" {
		if a.result.Opaque == nil {
			a.result.Opaque = map[string]string{}
		}
		a.result.Opaque["response_id"] = id
	}
	if u := asMap(chunk["usageMetadata"]); u != nil {
		a.result.Usage = geminiUsage(u)
	}
	candidates, _ := chunk["candidates"].([]any)
	if len(candidates) == 0 {
		return nil
	}
	cand := asMap(candidates[0])
	if fr, ok := cand["finishReason"].(string); ok && fr != "" {
		a.result.StopReason = fr
	}
	content := asMap(cand["content"])
	parts, _ := content["parts"].([]any)
	for _, rawPart := range parts {
		part := asMap(rawPart)
		if part == nil {
			continue
		}
		sig := extractThoughtSignature(part)
		if isThought, _ := part["thought"].(bool); isThought {
			if txt, _ := part["text"].(string); txt != "" {
				a.thinkBuf.WriteString(txt)
				emitDelta(onDelta, 0, trace.BlockThinking, txt)
			}
			if sig != "" {
				a.thinkSig = sig
			}
			continue
		}
		if fc := asMap(part["functionCall"]); fc != nil {
			name, _ := fc["name"].(string)
			id, _ := fc["id"].(string)
			if id == "" {
				id = fmt.Sprintf("call_%d", len(a.tools)+1)
			}
			args := nonNilMap(asMap(fc["args"]))
			blk := trace.Block{
				Type:  trace.BlockToolUse,
				ID:    id,
				Name:  name,
				Input: args,
			}
			if sig != "" {
				blk.Opaque = map[string]string{"thought_signature": sig}
			}
			emitToolDelta(onDelta, len(a.tools), id, name, marshalToolInput(args))
			a.tools = append(a.tools, blk)
			continue
		}
		if txt, _ := part["text"].(string); txt != "" {
			a.textBuf.WriteString(txt)
			emitDelta(onDelta, 1, trace.BlockText, txt)
			if sig != "" {
				a.textSig = sig
			}
		}
	}
	return nil
}

func (a *geminiAccumulator) finish() ActionResult {
	if a.thinkBuf.Len() > 0 || a.thinkSig != "" {
		blk := trace.Block{Type: trace.BlockThinking, Text: a.thinkBuf.String()}
		if a.thinkSig != "" {
			blk.Opaque = map[string]string{"thought_signature": a.thinkSig}
		}
		a.result.Content = append(a.result.Content, blk)
	}
	if a.textBuf.Len() > 0 {
		blk := trace.Block{Type: trace.BlockText, Text: a.textBuf.String()}
		if a.textSig != "" {
			blk.Opaque = map[string]string{"thought_signature": a.textSig}
		}
		a.result.Content = append(a.result.Content, blk)
	}
	a.result.Content = append(a.result.Content, a.tools...)
	return a.result
}

func parseGoogleGenAIJSON(r io.Reader, onDelta func(Delta)) (ActionResult, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return ActionResult{}, fmt.Errorf("google_genai JSON read: %w", err)
	}
	trimmed := strings.TrimSpace(string(body))
	var acc geminiAccumulator
	if strings.HasPrefix(trimmed, "[") {
		var chunks []map[string]any
		if err := json.Unmarshal(body, &chunks); err != nil {
			return ActionResult{}, fmt.Errorf("google_genai JSON array decode: %w", err)
		}
		for _, ch := range chunks {
			if err := acc.ingest(ch, onDelta); err != nil {
				return ActionResult{}, err
			}
		}
		return acc.finish(), nil
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return ActionResult{}, fmt.Errorf("google_genai JSON decode: %w", err)
	}
	if err := acc.ingest(doc, onDelta); err != nil {
		return ActionResult{}, err
	}
	return acc.finish(), nil
}

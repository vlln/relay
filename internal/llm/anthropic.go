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

func generateAnthropic(ctx context.Context, target ModelTarget, apiKey string, req *contracts.ModelRequest, emit EventSink) ([]map[string]any, error) {
	payload := buildAnthropicPayload(target, req)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := newHTTPRequest(ctx, target, http.MethodPost, "/v1/messages", apiKey, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	resp, err := httpClientFor(target, req).Do(httpReq)
	if err != nil {
		return nil, wrapHTTPDoError("anthropic", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, classifyHTTPError("anthropic", resp)
	}
	return readAnthropicSSEStream(resp.Body, emit)
}

func buildAnthropicPayload(target ModelTarget, req *contracts.ModelRequest) map[string]any {
	options := mergeOptions(req, target)
	payload := map[string]any{
		"model":      target.Model,
		"max_tokens": effectiveMaxTokens(target, req),
		"messages":   req.Messages,
		"stream":     true,
	}
	if req.System != "" {
		payload["system"] = req.System
	}
	if len(req.Tools) > 0 && target.Capabilities.Tools {
		payload["tools"] = normalizeAnthropicTools(req.Tools)
	}
	if options.Sampling.Temperature != nil {
		payload["temperature"] = *options.Sampling.Temperature
	}
	if options.Sampling.TopP != nil {
		payload["top_p"] = *options.Sampling.TopP
	}
	if len(options.Sampling.StopSequences) > 0 {
		payload["stop_sequences"] = options.Sampling.StopSequences
	}
	if len(options.ToolChoice) > 0 {
		payload["tool_choice"] = options.ToolChoice
	}
	if target.Capabilities.PromptCache && options.CacheRetention != "" {
		payload["cache_control"] = map[string]any{"type": options.CacheRetention}
	}
	if target.Capabilities.Reasoning && options.Reasoning.Enabled != nil && *options.Reasoning.Enabled {
		thinking := map[string]any{"type": "enabled"}
		if options.Reasoning.BudgetTokens > 0 {
			thinking["budget_tokens"] = options.Reasoning.BudgetTokens
		}
		payload["thinking"] = thinking
	}
	if target.Capabilities.Reasoning && options.Reasoning.Effort != "" {
		outputConfig, _ := payload["output_config"].(map[string]any)
		if outputConfig == nil {
			outputConfig = make(map[string]any)
		}
		outputConfig["effort"] = options.Reasoning.Effort
		payload["output_config"] = outputConfig
	}
	return payload
}

func normalizeAnthropicTools(tools []contracts.ToolDefinition) []map[string]any {
	result := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		result = append(result, map[string]any{
			"name":         tool.Name,
			"description":  tool.Description,
			"input_schema": schema,
		})
	}
	return result
}

func readAnthropicSSEStream(r io.Reader, emit EventSink) ([]map[string]any, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var events []map[string]any
	emitted := 0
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
		events = append(events, normalizeAnthropicEvent(raw)...)
		var err error
		emitted, err = emitNewEvents(events, emitted, emit)
		if err != nil {
			return events, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func normalizeAnthropicEvent(raw map[string]any) []map[string]any {
	eventType, _ := raw["type"].(string)
	switch eventType {
	case "message_start":
		return []map[string]any{{"type": "message_start", "message": raw["message"]}}
	case "content_block_start":
		return []map[string]any{{"type": "content_block_start", "index": raw["index"], "content_block": raw["content_block"]}}
	case "content_block_delta":
		delta, _ := raw["delta"].(map[string]any)
		if delta == nil {
			return nil
		}
		return []map[string]any{{"type": "content_block_delta", "index": raw["index"], "delta": delta}}
	case "content_block_stop":
		return []map[string]any{{"type": "content_block_stop", "index": raw["index"]}}
	case "message_delta":
		event := map[string]any{"type": "message_delta", "delta": raw["delta"], "usage": raw["usage"]}
		if usage, _ := raw["usage"].(map[string]any); usage != nil {
			if cacheUsage := cacheUsageFromUsage(usage); cacheUsage != nil {
				event["cache_usage"] = cacheUsage
			}
		}
		return []map[string]any{event}
	case "message_stop":
		return []map[string]any{{"type": "message_stop"}}
	case "ping":
		return []map[string]any{{"type": "ping"}}
	case "error":
		return []map[string]any{{"type": "error", "error": raw["error"]}}
	default:
		return []map[string]any{{"type": eventType}}
	}
}

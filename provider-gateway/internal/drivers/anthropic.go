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

type Anthropic struct{}

func (Anthropic) Generate(ctx context.Context, resolved config.Resolved, req protocol.Request) ([]protocol.Event, error) {
	return Anthropic{}.generate(ctx, resolved, req, nil)
}

func (Anthropic) GenerateStream(ctx context.Context, resolved config.Resolved, req protocol.Request, emit EventSink) ([]protocol.Event, error) {
	return Anthropic{}.generate(ctx, resolved, req, emit)
}

func (Anthropic) generate(ctx context.Context, resolved config.Resolved, req protocol.Request, emit EventSink) ([]protocol.Event, error) {
	baseURL := strings.TrimRight(resolved.Channel.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	apiKey, err := channelAPIKey(resolved)
	if err != nil {
		return nil, err
	}

	payload := buildAnthropicPayload(resolved, req)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	timeout := requestTimeout(resolved, req.Options)
	httpClient := &http.Client{Timeout: timeout}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("x-api-key", apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("anthropic API error %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return readAnthropicSSEStream(resp.Body, emit)
}

func buildAnthropicPayload(resolved config.Resolved, req protocol.Request) map[string]any {
	maxTokens := req.Options.MaxTokens
	if maxTokens == 0 {
		maxTokens = resolved.Defaults.MaxTokens
	}
	if maxTokens == 0 {
		maxTokens = 4096
	}
	payload := map[string]any{
		"model":      resolved.ProviderModel,
		"max_tokens": maxTokens,
		"messages":   req.Messages,
		"stream":     true,
	}
	if req.System != "" {
		payload["system"] = req.System
	}
	if len(req.Tools) > 0 {
		payload["tools"] = normalizeAnthropicTools(req.Tools)
	}
	if req.Options.Sampling.Temperature != nil {
		payload["temperature"] = *req.Options.Sampling.Temperature
	}
	if req.Options.Sampling.TopP != nil {
		payload["top_p"] = *req.Options.Sampling.TopP
	}
	if len(req.Options.Sampling.StopSequences) > 0 {
		payload["stop_sequences"] = req.Options.Sampling.StopSequences
	}
	if len(req.Options.ToolChoice) > 0 {
		payload["tool_choice"] = req.Options.ToolChoice
	}
	if req.Options.SessionID != "" {
		payload["metadata"] = map[string]any{"user_id": req.Options.SessionID}
	}
	if req.Options.CacheRetention != "" {
		payload["cache_control"] = map[string]any{"type": req.Options.CacheRetention}
	}
	for key, value := range req.Options.ProviderOptions {
		payload[key] = value
	}
	if req.Options.Reasoning.Enabled != nil && *req.Options.Reasoning.Enabled {
		thinking := map[string]any{"type": "enabled"}
		if req.Options.Reasoning.BudgetTokens > 0 {
			thinking["budget_tokens"] = req.Options.Reasoning.BudgetTokens
		}
		payload["thinking"] = thinking
	}
	if req.Options.Reasoning.Effort != "" {
		outputConfig, _ := payload["output_config"].(map[string]any)
		if outputConfig == nil {
			outputConfig = make(map[string]any)
		}
		outputConfig["effort"] = req.Options.Reasoning.Effort
		payload["output_config"] = outputConfig
	}
	return payload
}

func normalizeAnthropicTools(tools []protocol.ToolDefinition) []map[string]any {
	result := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.InputSchema
		if schema == nil {
			schema = tool.Parameters
		}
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

func readAnthropicSSE(r io.Reader) ([]protocol.Event, error) {
	return readAnthropicSSEStream(r, nil)
}

func readAnthropicSSEStream(r io.Reader, emit EventSink) ([]protocol.Event, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var events []protocol.Event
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

func normalizeAnthropicEvent(raw map[string]any) []protocol.Event {
	eventType, _ := raw["type"].(string)
	switch eventType {
	case "message_start":
		return []protocol.Event{{"type": "message_start", "message": raw["message"]}}
	case "content_block_start":
		return []protocol.Event{{"type": "content_block_start", "index": raw["index"], "content_block": raw["content_block"]}}
	case "content_block_delta":
		delta, _ := raw["delta"].(map[string]any)
		if delta == nil {
			return nil
		}
		switch deltaType, _ := delta["type"].(string); deltaType {
		case "text_delta", "input_json_delta", "thinking_delta", "signature_delta":
			return []protocol.Event{{"type": "content_block_delta", "index": raw["index"], "delta": delta}}
		default:
			return []protocol.Event{{"type": "content_block_delta", "index": raw["index"], "delta": delta}}
		}
	case "content_block_stop":
		return []protocol.Event{{"type": "content_block_stop", "index": raw["index"]}}
	case "message_delta":
		event := protocol.Event{"type": "message_delta", "delta": raw["delta"], "usage": raw["usage"]}
		if usage, _ := raw["usage"].(map[string]any); usage != nil {
			if cacheUsage := cacheUsageFromUsage(usage); cacheUsage != nil {
				event["cache_usage"] = cacheUsage
			}
		}
		return []protocol.Event{event}
	case "message_stop":
		return []protocol.Event{{"type": "message_stop"}}
	case "ping":
		return []protocol.Event{{"type": "ping"}}
	case "error":
		return []protocol.Event{{"type": "error", "error": raw["error"]}}
	default:
		return []protocol.Event{{"type": eventType}}
	}
}

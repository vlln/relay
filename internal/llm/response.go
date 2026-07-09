package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"relay/internal/contracts"
	"relay/internal/storage"
)

type Event map[string]any
type EventSink func(map[string]any) error

func emitNewEvents(events []map[string]any, emitted int, emit EventSink) (int, error) {
	if emit == nil {
		return len(events), nil
	}
	for emitted < len(events) {
		if err := emit(events[emitted]); err != nil {
			return emitted, err
		}
		emitted++
	}
	return emitted, nil
}

func collectResponse(events []map[string]any, streamStore *storage.AppendOnlyRecordStore) (*contracts.ModelResponse, error) {
	type blockAccum struct {
		blockType string
		id        string
		name      string
		textParts []string
		jsonParts []string
	}
	blocksByIndex := make(map[int]*blockAccum)
	var blockOrder []int
	var model string
	var rawUsage map[string]any
	var stopReason string
	var responseID string
	var cacheUsage map[string]any
	var diagnostics map[string]any
	stopped := false

	for _, event := range events {
		if streamStore != nil {
			streamStore.Append(event)
		}
		eventType, _ := event["type"].(string)
		switch eventType {
		case contracts.EventMessageStart:
			if msg, ok := event["message"].(map[string]any); ok {
				if m, ok := msg["model"].(string); ok && m != "" {
					model = m
				}
			}
		case contracts.EventContentBlockStart:
			cb, _ := event["content_block"].(map[string]any)
			if cb == nil {
				continue
			}
			index := eventIndex(event)
			blockType, _ := cb["type"].(string)
			ba := &blockAccum{blockType: blockType}
			if blockType == "tool_use" {
				ba.id, _ = cb["id"].(string)
				ba.name, _ = cb["name"].(string)
			}
			if text, ok := cb["text"].(string); ok && text != "" {
				ba.textParts = append(ba.textParts, text)
			}
			blocksByIndex[index] = ba
			blockOrder = append(blockOrder, index)
		case contracts.EventContentBlockDelta:
			index := eventIndex(event)
			ba, ok := blocksByIndex[index]
			if !ok {
				continue
			}
			delta, _ := event["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			deltaType, _ := delta["type"].(string)
			switch deltaType {
			case "text_delta":
				if text, ok := delta["text"].(string); ok && text != "" {
					ba.textParts = append(ba.textParts, text)
				}
			case "thinking_delta":
				if text, ok := delta["thinking"].(string); ok && text != "" {
					ba.textParts = append(ba.textParts, text)
				} else if text, ok := delta["text"].(string); ok && text != "" {
					ba.textParts = append(ba.textParts, text)
				}
			case "input_json_delta":
				if pj, ok := delta["partial_json"].(string); ok && pj != "" {
					ba.jsonParts = append(ba.jsonParts, pj)
				}
			}
		case contracts.EventMessageDelta:
			if d, ok := event["delta"].(map[string]any); ok {
				if sr, ok := d["stop_reason"].(string); ok {
					stopReason = sr
				}
			}
			if u, ok := event["usage"]; ok {
				if um, ok := u.(map[string]any); ok {
					rawUsage = um
				}
			}
			if id, _ := event["response_id"].(string); id != "" {
				responseID = id
			}
			if cu, ok := event["cache_usage"].(map[string]any); ok {
				cacheUsage = cu
			}
			if d, ok := event["diagnostics"].(map[string]any); ok {
				diagnostics = d
			}
		case contracts.EventMessageStop:
			stopped = true
		case "ping":
		case contracts.EventError:
			errMsg, _ := event["error"].(string)
			if errMsg == "" {
				errMsg, _ = event["reason"].(string)
			}
			if errMsg == "" {
				errMsg = "model error"
			}
			return nil, fmt.Errorf("model error: %s", errMsg)
		}
	}
	if !stopped {
		return nil, fmt.Errorf("model stream ended without message_stop event")
	}

	var content []contracts.ContentBlock
	var pendingTextParts []string
	flushText := func() {
		if len(pendingTextParts) > 0 {
			content = append(content, contracts.ContentBlock{Type: "text", Text: strings.Join(pendingTextParts, "")})
			pendingTextParts = nil
		}
	}
	for _, idx := range blockOrder {
		ba := blocksByIndex[idx]
		if ba == nil {
			continue
		}
		switch ba.blockType {
		case "text":
			pendingTextParts = append(pendingTextParts, ba.textParts...)
		case "tool_use":
			flushText()
			cb := contracts.ContentBlock{Type: "tool_use", ID: ba.id, Name: ba.name}
			combined := strings.Join(ba.jsonParts, "")
			if combined != "" {
				var input map[string]any
				if err := json.Unmarshal([]byte(combined), &input); err != nil {
					input = map[string]any{"_raw": combined}
				}
				cb.Input = input
			} else {
				cb.Input = map[string]any{}
			}
			content = append(content, cb)
		case "thinking", "redacted_thinking", "reasoning_summary":
			content = append(content, contracts.ContentBlock{Type: ba.blockType, Text: strings.Join(ba.textParts, "")})
		default:
			flushText()
			content = append(content, contracts.ContentBlock{Type: ba.blockType, Text: strings.Join(ba.textParts, "")})
		}
	}
	flushText()

	return &contracts.ModelResponse{
		Content:     content,
		Model:       model,
		Usage:       normalizeUsage(rawUsage, cacheUsage),
		StopReason:  stopReason,
		ResponseID:  responseID,
		CacheUsage:  cacheUsage,
		Diagnostics: diagnostics,
	}, nil
}

func normalizeUsage(rawUsage map[string]any, cacheUsage map[string]any) *contracts.Usage {
	if rawUsage == nil && cacheUsage == nil {
		return nil
	}
	usage := &contracts.Usage{}
	if rawUsage != nil {
		usage.Input = firstInt(rawUsage, "input", "input_tokens", "prompt_tokens", "promptTokens", "prompt_token_count", "promptTokenCount")
		usage.Output = firstInt(rawUsage, "output", "output_tokens", "completion_tokens", "completionTokens", "completion_token_count", "completionTokenCount")
		usage.CacheRead = firstInt(rawUsage, "cacheRead", "cache_read", "cache_read_input_tokens", "cached_tokens", "cachedTokens")
		usage.CacheWrite = firstInt(rawUsage, "cacheWrite", "cache_write", "cache_creation_input_tokens", "cache_write_input_tokens", "cacheCreationInputTokens")
		usage.TotalTokens = firstInt(rawUsage, "totalTokens", "total_tokens", "totalTokenCount", "total_token_count")
		if cost, ok := rawUsage["cost"].(map[string]any); ok {
			usage.Cost = cost
		}
	}
	if cacheUsage != nil {
		if usage.CacheRead == 0 {
			usage.CacheRead = firstInt(cacheUsage, "cacheRead", "cache_read", "cache_read_input_tokens", "cached_tokens", "cachedTokens")
		}
		if usage.CacheWrite == 0 {
			usage.CacheWrite = firstInt(cacheUsage, "cacheWrite", "cache_write", "cache_creation_input_tokens", "cache_write_input_tokens", "cacheCreationInputTokens")
		}
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
	}
	if usage.Input == 0 && usage.Output == 0 && usage.CacheRead == 0 && usage.CacheWrite == 0 && usage.TotalTokens == 0 && usage.Cost == nil {
		return nil
	}
	return usage
}

func firstInt(values map[string]any, keys ...string) int {
	for _, key := range keys {
		if value, ok := values[key]; ok {
			if n, ok := numberToInt(value); ok {
				return n
			}
		}
	}
	return 0
}

func numberToInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return int(math.Round(v)), true
		}
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return int(math.Round(f)), true
		}
	}
	return 0, false
}

func eventIndex(event map[string]any) int {
	return intFromAny(event["index"])
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(math.Round(n))
	case int:
		return n
	default:
		return 0
	}
}

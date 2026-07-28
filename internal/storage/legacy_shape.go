package storage

// legacy_shape.go holds the v1-shaped projection helpers shared by SessionStore's
// compatibility surface (AR-005): tree previews/metadata, rewindable detection,
// context-message shaping, and model-options merging. They operate on the
// v1 map shape produced by legacyEntry.

import (
	"encoding/json"
	"strings"

	"relay/internal/contracts"
)

func isUserAuthoredTextMessage(msg map[string]any) bool {
	role, _ := msg["role"].(string)
	if role != "user" {
		return false
	}
	content := msg["content"]
	if text, ok := content.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	for _, block := range blocks {
		bm, ok := block.(map[string]any)
		if !ok {
			continue
		}
		blockType, _ := bm["type"].(string)
		if blockType == "text" {
			text, _ := bm["text"].(string)
			if strings.TrimSpace(text) != "" {
				return true
			}
		}
	}
	return false
}

func previewEntry(entry map[string]any) string {
	switch t, _ := entry["type"].(string); t {
	case contracts.KernelEventTypeMessage:
		msg, _ := entry["message"].(map[string]any)
		return previewContent(msg["content"])
	case contracts.KernelEventTypeCompaction, contracts.KernelEventTypeBranchSummary:
		summary, _ := entry["summary"].(string)
		return truncatePreview(summary)
	default:
		return ""
	}
}

func previewContent(content any) string {
	switch v := content.(type) {
	case string:
		return truncatePreview(v)
	case []any:
		var parts []string
		for _, block := range v {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			switch bm["type"] {
			case "text":
				if text, _ := bm["text"].(string); text != "" {
					parts = append(parts, text)
				}
			case "tool_use":
				name, _ := bm["name"].(string)
				if name == "" {
					name = "tool"
				}
				parts = append(parts, "Tool call: "+name)
			case "tool_result":
				parts = append(parts, "Tool result")
			}
		}
		return truncatePreview(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func truncatePreview(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 160 {
		return s
	}
	return strings.TrimSpace(s[:157]) + "..."
}

func metadataEntry(entry map[string]any) map[string]any {
	metadata := make(map[string]any)
	if msg, ok := entry["message"].(map[string]any); ok {
		for _, key := range []string{"model", "usage", "stopReason", "responseId", "cacheUsage", "diagnostics"} {
			if value, ok := msg[key]; ok {
				metadata[key] = value
			}
		}
	}
	for _, key := range []string{"details", "model", "tokensBefore", "messageCountBefore", "firstKeptEntryId", "fromId"} {
		if value, ok := entry[key]; ok {
			metadata[key] = value
		}
	}
	return metadata
}

func isEmptyAbortedAssistantMessage(msg map[string]any, content any) bool {
	if stopReason, _ := msg["stopReason"].(string); stopReason != "aborted" {
		return false
	}
	switch blocks := content.(type) {
	case []any:
		return len(blocks) == 0
	default:
		return false
	}
}

func latestCompaction(entries []map[string]any) map[string]any {
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if t, _ := entry["type"].(string); t == contracts.KernelEventTypeCompaction {
			return entry
		}
	}
	return nil
}

func handoffTemplateForCompaction(compaction map[string]any, fallback string) string {
	if template, _ := compaction["handoffTemplate"].(string); strings.TrimSpace(template) != "" {
		return template
	}
	if details, _ := compaction["details"].(map[string]any); details != nil {
		if template, _ := details["handoffTemplate"].(string); strings.TrimSpace(template) != "" {
			return template
		}
	}
	return fallback
}

func jsonString(s string) json.RawMessage {
	data, _ := json.Marshal(s)
	return json.RawMessage(data)
}

func marshalContent(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return json.RawMessage(data)
}

func mergeModelOptions(base, override contracts.ModelOptions) contracts.ModelOptions {
	result := base
	if override.MaxTokens != 0 {
		result.MaxTokens = override.MaxTokens
	}
	if override.Sampling.Temperature != nil {
		result.Sampling.Temperature = override.Sampling.Temperature
	}
	if override.Sampling.TopP != nil {
		result.Sampling.TopP = override.Sampling.TopP
	}
	if len(override.Sampling.StopSequences) > 0 {
		result.Sampling.StopSequences = override.Sampling.StopSequences
	}
	if override.Reasoning.Enabled != nil {
		result.Reasoning.Enabled = override.Reasoning.Enabled
	}
	if override.Reasoning.Effort != "" {
		result.Reasoning.Effort = override.Reasoning.Effort
	}
	if override.Reasoning.BudgetTokens != 0 {
		result.Reasoning.BudgetTokens = override.Reasoning.BudgetTokens
	}
	if override.Reasoning.Display != "" {
		result.Reasoning.Display = override.Reasoning.Display
	}
	if override.CacheRetention != "" {
		result.CacheRetention = override.CacheRetention
	}
	if override.TimeoutMs != 0 {
		result.TimeoutMs = override.TimeoutMs
	}
	if override.MaxRetries != 0 {
		result.MaxRetries = override.MaxRetries
	}
	if len(override.ToolChoice) > 0 {
		result.ToolChoice = override.ToolChoice
	}
	if len(override.ResponseFormat) > 0 {
		result.ResponseFormat = override.ResponseFormat
	}
	return result
}

package llm

import (
	"encoding/json"
	"strings"

	"relay/internal/contracts"
)

func stringifyContent(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	// Try as plain string first.
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	// Fallback: return the raw JSON as a string.
	return string(content)
}

func mapOpenAIStopReason(reason string) string {
	switch reason {
	case "tool_calls", "function_call":
		return "tool_use"
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	default:
		return reason
	}
}

func normalizeOpenAITools(tools []contracts.ToolDefinition, responses bool) []map[string]any {
	result := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if responses {
			result = append(result, map[string]any{
				"type":        "function",
				"name":        tool.Name,
				"description": tool.Description,
				"parameters":  schema,
			})
			continue
		}
		result = append(result, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        tool.Name,
				"description": tool.Description,
				"parameters":  schema,
			},
		})
	}
	return result
}

func assistantBlocks(content json.RawMessage) ([]map[string]any, bool) {
	var blocks []contracts.ContentBlock
	if err := json.Unmarshal(content, &blocks); err != nil || len(blocks) == 0 {
		return nil, false
	}
	result := make([]map[string]any, 0, len(blocks))
	for _, block := range blocks {
		result = append(result, contentBlockToMap(block))
	}
	return result, true
}

func contentBlockToMap(b contracts.ContentBlock) map[string]any {
	m := map[string]any{"type": b.Type}
	if b.Text != "" {
		m["text"] = b.Text
	}
	if b.ID != "" {
		m["id"] = b.ID
	}
	if b.Name != "" {
		m["name"] = b.Name
	}
	if b.Input != nil {
		m["input"] = b.Input
	}
	return m
}

func joinTextParts(parts []string) string {
	return strings.Join(parts, "")
}

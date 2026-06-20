package session

import (
	"strings"

	"relay/internal/contracts"
	"relay/internal/storage"
)

type TurnRecorder interface {
	AppendAssistant(response *contracts.ProviderResponse) error
	AppendToolResults(results []RecordedToolResult) error
	AppendFailure(stopReason, message string, diagnostics map[string]any) error
}

type RecordedToolResult struct {
	ToolCallID string
	Content    string
	IsError    bool
}

type eventLogTurnRecorder struct {
	eventLog *storage.KernelEventLog
}

func (r *eventLogTurnRecorder) AppendAssistant(response *contracts.ProviderResponse) error {
	assistantMsg := map[string]any{
		"role":    "assistant",
		"content": contentBlocksToRaw(response.Content),
	}
	if response.Model != "" {
		assistantMsg["model"] = response.Model
	}
	if response.Usage != nil {
		assistantMsg["usage"] = response.Usage
	}
	if response.StopReason != "" {
		assistantMsg["stopReason"] = response.StopReason
	}
	if response.ResponseID != "" {
		assistantMsg["responseId"] = response.ResponseID
	}
	if response.CacheUsage != nil {
		assistantMsg["cacheUsage"] = response.CacheUsage
	}
	if response.Diagnostics != nil {
		assistantMsg["diagnostics"] = response.Diagnostics
	}
	return r.eventLog.AppendMessage(assistantMsg)
}

func (r *eventLogTurnRecorder) AppendToolResults(results []RecordedToolResult) error {
	if len(results) == 0 {
		return nil
	}
	blocks := make([]any, 0, len(results))
	for _, result := range results {
		blocks = append(blocks, map[string]any{
			"type":        "tool_result",
			"tool_use_id": result.ToolCallID,
			"content":     result.Content,
			"is_error":    result.IsError,
		})
	}
	return r.eventLog.AppendMessage(map[string]any{
		"role":    "user",
		"content": blocks,
	})
}

func (r *eventLogTurnRecorder) AppendFailure(stopReason, message string, diagnostics map[string]any) error {
	if strings.TrimSpace(message) == "" {
		message = stopReason
	}
	content := []any{map[string]any{"type": "text", "text": message}}
	if stopReason == "aborted" {
		content = []any{}
	}
	msg := map[string]any{
		"role":         "assistant",
		"content":      content,
		"stopReason":   stopReason,
		"errorMessage": message,
	}
	if len(diagnostics) > 0 {
		msg["diagnostics"] = diagnostics
	}
	return r.eventLog.AppendMessage(msg)
}

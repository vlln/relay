package session

import (
	"relay/internal/contracts"
	"relay/internal/storage"
)

type TurnRecorder interface {
	AppendUser(content any) error
	AppendAssistant(response *contracts.ModelResponse) error
	AppendToolResults(results []RecordedToolResult) error
}

type RecordedToolResult struct {
	ToolCallID string
	Content    string
	IsError    bool
}

type eventLogTurnRecorder struct {
	eventLog *storage.KernelEventLog
}

type emittingTurnRecorder struct {
	inner    TurnRecorder
	eventLog *storage.KernelEventLog
	egress   contracts.EgressSink
}

func newEmittingTurnRecorder(inner TurnRecorder, eventLog *storage.KernelEventLog, egress contracts.EgressSink) *emittingTurnRecorder {
	return &emittingTurnRecorder{
		inner:    inner,
		eventLog: eventLog,
		egress:   egress,
	}
}

func (r *emittingTurnRecorder) emitAppended(start int) {
	entries := r.eventLog.Entries()
	if start < 0 {
		start = 0
	}
	for i := start; i < len(entries); i++ {
		r.egress.OnEvent(entries[i])
	}
}

func (r *emittingTurnRecorder) AppendAssistant(response *contracts.ModelResponse) error {
	start := len(r.eventLog.Entries())
	if err := r.inner.AppendAssistant(response); err != nil {
		return err
	}
	r.emitAppended(start)
	return nil
}

func (r *emittingTurnRecorder) AppendUser(content any) error {
	start := len(r.eventLog.Entries())
	if err := r.inner.AppendUser(content); err != nil {
		return err
	}
	r.emitAppended(start)
	return nil
}

func (r *emittingTurnRecorder) AppendToolResults(results []RecordedToolResult) error {
	start := len(r.eventLog.Entries())
	if err := r.inner.AppendToolResults(results); err != nil {
		return err
	}
	r.emitAppended(start)
	return nil
}


func (r *eventLogTurnRecorder) AppendUser(content any) error {
	return r.eventLog.AppendMessage(map[string]any{
		"role":    "user",
		"content": content,
	})
}

func (r *eventLogTurnRecorder) AppendAssistant(response *contracts.ModelResponse) error {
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


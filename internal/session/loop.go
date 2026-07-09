package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"relay/internal/contracts"
)

var errTurnAborted = errors.New("turn aborted")

type contextRecordsModel interface {
	Entries() []map[string]any
}

type turnLoop struct {
	projector interface {
		BuildModelRequest() (*contracts.ModelRequest, error)
	}
	model          contracts.ModelRuntime
	recorder       TurnRecorder
	policy         TurnPolicy
	tools          ToolExecutor
	contextRecords contextRecordsModel
	ctx            context.Context
	drainSteering  func() []string
}

func (l *turnLoop) Run() (bool, error) {
	for {
		if err := l.ctx.Err(); err != nil {
			return false, fmt.Errorf("%w: %v", errTurnAborted, err)
		}
		if l.drainSteering != nil {
			for _, message := range l.drainSteering() {
				if err := l.recorder.AppendUser(message); err != nil {
					return false, fmt.Errorf("append steered user message: %w", err)
				}
			}
		}
		req, err := l.projector.BuildModelRequest()
		if err != nil {
			return false, fmt.Errorf("build request: %w", err)
		}

		response, err := l.model.Generate(l.ctx, req)
		if err != nil {
			if l.ctx.Err() != nil {
				return false, fmt.Errorf("%w: %v", errTurnAborted, err)
			}
			return false, contracts.NewModelUnavailableError("%v", err)
		}

		if err := l.recorder.AppendAssistant(response); err != nil {
			return false, fmt.Errorf("append assistant message: %w", err)
		}

		var textParts []string
		var toolCalls []map[string]any
		for _, block := range response.Content {
			switch block.Type {
			case "text":
				textParts = append(textParts, block.Text)
			case "tool_use":
				toolCalls = append(toolCalls, map[string]any{
					"id":    block.ID,
					"name":  block.Name,
					"input": block.Input,
				})
			}
		}
		text := strings.Join(textParts, "")

		if len(toolCalls) == 0 {
			var toolResults []map[string]any
			return l.policy.AfterAssistantText(text, toolResults, l.contextRecords.Entries()), nil
		}

		toolResults := make([]RecordedToolResult, 0, len(toolCalls))
		for _, tc := range toolCalls {
				result, _ := l.executeToolCall(l.ctx, tc)
			toolResults = append(toolResults, result)
		}
		if err := l.recorder.AppendToolResults(toolResults); err != nil {
			return false, fmt.Errorf("append tool results: %w", err)
		}
	}
}

func (l *turnLoop) executeToolCall(ctx context.Context, toolCall map[string]any) (result RecordedToolResult, err error) {
	preResult := l.policy.BeforeTool(toolCall)
	if preResult.Blocked {
		reason := preResult.Reason
		if reason == "" {
			reason = "blocked"
		}
		id, _ := toolCall["id"].(string)
		return RecordedToolResult{ToolCallID: id, Content: reason, IsError: true}, nil
	}

	call := toolCallFromRaw(toolCall)
	call.Name = strings.TrimSpace(call.Name)

	// Panic recovery: a misbehaving tool must not crash the session.
	defer func() {
		if r := recover(); r != nil {
			result = RecordedToolResult{
				ToolCallID: call.ID,
				Content:    fmt.Sprintf("tool execution panicked: %v", r),
				IsError:    true,
			}
			err = nil
		}
	}()

	// Per-tool timeout: prevent a single tool from hanging the turn indefinitely.
	const defaultToolTimeout = 30 * time.Second
	execCtx, cancel := context.WithTimeout(ctx, defaultToolTimeout)
	defer cancel()

	toolResult := l.tools.Execute(execCtx, call)

	if execCtx.Err() != nil {
		return RecordedToolResult{
			ToolCallID: call.ID,
			Content:    fmt.Sprintf("tool execution timed out after %v", defaultToolTimeout),
			IsError:    true,
		}, nil
	}

	patch := l.policy.AfterTool(toolCall, toolResult.Content, toolResult.IsError)
	if strings.TrimSpace(patch.AdditionalContext) != "" {
		if strings.TrimSpace(patch.Content) == "" {
			patch.Content = patch.AdditionalContext
		} else {
			patch.Content = patch.Content + "\n" + patch.AdditionalContext
		}
	}

	return RecordedToolResult{ToolCallID: call.ID, Content: patch.Content, IsError: patch.IsError}, nil
}

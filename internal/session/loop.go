package session

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"relay/internal/contracts"
)

var errTurnAborted = errors.New("turn aborted")

type contextRecordsProvider interface {
	Entries() []map[string]any
}

type turnLoop struct {
	projector interface {
		BuildProviderRequest() (*contracts.ProviderRequest, error)
	}
	provider       contracts.ProviderProtocol
	recorder       TurnRecorder
	policy         TurnPolicy
	tools          ToolExecutor
	contextRecords contextRecordsProvider
	ctx            context.Context
	steerCh        <-chan struct{}
	setSteerCancel func(context.CancelFunc)
}

func (l *turnLoop) Run() (bool, error) {
providerLoop:
	for {
		if err := l.ctx.Err(); err != nil {
			if appendErr := l.recorder.AppendFailure("aborted", "Operation aborted", map[string]any{"source": "kernel", "cause": err.Error()}); appendErr != nil {
				return false, fmt.Errorf("append aborted assistant message: %w", appendErr)
			}
			return false, fmt.Errorf("%w: %v", errTurnAborted, err)
		}
		req, err := l.projector.BuildProviderRequest()
		if err != nil {
			return false, fmt.Errorf("build request: %w", err)
		}

		stepCtx, stepCancel := context.WithCancel(l.ctx)
		l.setSteerCancel(stepCancel)
		response, err := l.provider.Generate(stepCtx, req)
		stepCancel()
		l.setSteerCancel(nil)
		if err != nil {
			if stepCtx.Err() != nil && l.ctx.Err() == nil {
				select {
				case <-l.steerCh:
					continue
				default:
				}
			}
			stopReason := "error"
			if l.ctx.Err() != nil {
				stopReason = "aborted"
			}
			message := err.Error()
			diagnostics := map[string]any{"source": "provider"}
			if stopReason == "aborted" {
				message = "Operation aborted"
				diagnostics["cause"] = err.Error()
			}
			if appendErr := l.recorder.AppendFailure(stopReason, message, diagnostics); appendErr != nil {
				return false, fmt.Errorf("append provider failure assistant message: %w", appendErr)
			}
			if stopReason == "aborted" {
				return false, fmt.Errorf("%w: %v", errTurnAborted, err)
			}
			return false, contracts.NewProviderUnavailableError("%v", err)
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
			stepCtx, stepCancel := context.WithCancel(l.ctx)
			l.setSteerCancel(stepCancel)
			result, err := l.executeToolCall(stepCtx, tc)
			stepCancel()
			l.setSteerCancel(nil)
			if err != nil {
				if stepCtx.Err() != nil && l.ctx.Err() == nil {
					select {
					case <-l.steerCh:
						continue providerLoop
					default:
					}
				}
				return false, fmt.Errorf("execute tool call: %w", err)
			}
			toolResults = append(toolResults, result)
		}
		if err := l.recorder.AppendToolResults(toolResults); err != nil {
			return false, fmt.Errorf("append tool results: %w", err)
		}
	}
}

func (l *turnLoop) executeToolCall(ctx context.Context, toolCall map[string]any) (RecordedToolResult, error) {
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
	result := l.tools.Execute(ctx, call)

	patch := l.policy.AfterTool(toolCall, result.Content, result.IsError)
	if strings.TrimSpace(patch.AdditionalContext) != "" {
		if strings.TrimSpace(patch.Content) == "" {
			patch.Content = patch.AdditionalContext
		} else {
			patch.Content = patch.Content + "\n" + patch.AdditionalContext
		}
	}

	return RecordedToolResult{ToolCallID: call.ID, Content: patch.Content, IsError: patch.IsError}, nil
}

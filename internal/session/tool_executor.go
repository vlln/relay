package session

import (
	"context"
)

type ToolCall struct {
	ID    string
	Name  string
	Input map[string]any
	Raw   map[string]any
}

type ToolResult struct {
	Content string
	IsError bool
}

type ToolExecutor interface {
	Execute(ctx context.Context, call ToolCall) ToolResult
}

type sessionToolExecutor struct {
	registry      *SessionToolRegistry
	normalizeArgs func(map[string]any) map[string]any
}

func (e *sessionToolExecutor) Execute(ctx context.Context, call ToolCall) ToolResult {
	if e.registry == nil {
		return ToolResult{Content: "tool registry is not initialized", IsError: true}
	}
	args := call.Input
	if args == nil && e.normalizeArgs != nil {
		args = e.normalizeArgs(call.Raw)
	}
	result := e.registry.Execute(ctx, call.Name, args)
	return ToolResult{Content: result.Raw, IsError: result.IsError}
}

func toolCallFromRaw(raw map[string]any) ToolCall {
	id, _ := raw["id"].(string)
	name, _ := raw["name"].(string)
	var input map[string]any
	if args, ok := raw["input"].(map[string]any); ok {
		input = args
	}
	return ToolCall{ID: id, Name: name, Input: input, Raw: raw}
}

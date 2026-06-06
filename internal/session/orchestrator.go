package session

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"relay-go/internal/contracts"
	"relay-go/internal/runtime"
	"relay-go/internal/storage"
)

// TurnOrchestrator manages the execution of a single turn: provider call, tool dispatch,
// refresh, and exit logic.
type TurnOrchestrator struct {
	workspace         *Workspace
	eventLog          *storage.KernelEventLog
	provider          contracts.ProviderProtocol
	tools             *SessionToolRegistry
	refreshEnvBuilder func() map[string]string
	nextJSONEvent     func() (*contracts.IngressEvent, error)
	egress            contracts.EgressSink
	hookScripts       map[string][]HookEntry
	mu                sync.Mutex
	cancelCurrent     context.CancelFunc
	turnSeq           uint64
}

// NewTurnOrchestrator creates a turn orchestrator with discovered hook scripts.
func NewTurnOrchestrator(
	workspace *Workspace,
	eventLog *storage.KernelEventLog,
	provider contracts.ProviderProtocol,
	tools *SessionToolRegistry,
	refreshEnvBuilder func() map[string]string,
) *TurnOrchestrator {
	t := &TurnOrchestrator{
		workspace:         workspace,
		eventLog:          eventLog,
		provider:          provider,
		tools:             tools,
		refreshEnvBuilder: refreshEnvBuilder,
		hookScripts:       make(map[string][]HookEntry),
	}

	for _, slot := range []string{HookPreProvider, HookPreTool, HookPostTool, HookShouldStop} {
		scripts, _ := workspace.HookScripts(slot)
		t.hookScripts[slot] = scripts
	}
	return t
}

func (t *TurnOrchestrator) SetApprovalIO(next func() (*contracts.IngressEvent, error), egress contracts.EgressSink) {
	t.nextJSONEvent = next
	t.egress = egress
}

// SessionID returns the session identifier (the session directory name).
func (t *TurnOrchestrator) SessionID() string {
	return filepath.Base(t.workspace.SessionDir)
}

func (t *TurnOrchestrator) normalizeToolArgs(toolCall map[string]any) map[string]any {
	input, ok := toolCall["input"]
	if !ok {
		return map[string]any{}
	}
	if args, ok := input.(map[string]any); ok {
		return args
	}
	if s, ok := input.(string); ok {
		var loaded map[string]any
		if err := json.Unmarshal([]byte(s), &loaded); err == nil {
			return loaded
		}
	}
	return map[string]any{}
}

func (t *TurnOrchestrator) admitToolResult(toolCallID string, content string, isError bool) error {
	return t.eventLog.AppendMessage(map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{
				"type":        "tool_result",
				"tool_use_id": toolCallID,
				"content":     content,
				"is_error":    isError,
			},
		},
	})
}

// --- Hook invocations ---

func (t *TurnOrchestrator) invokePreProvider(providerRequest map[string]any) (map[string]any, error) {
	entries := t.hookScripts[HookPreProvider]
	if len(entries) == 0 {
		return providerRequest, nil
	}
	payload := map[string]any{
		"slot":             HookPreProvider,
		"provider_request": providerRequest,
		"session_id":       t.SessionID(),
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		return nil, fmt.Errorf("pre_provider hook blocked: %w", err)
	}
	if err != nil {
		return providerRequest, nil
	}
	if revised, ok := result["provider_request"].(map[string]any); ok {
		return revised, nil
	}
	return providerRequest, nil
}

func (t *TurnOrchestrator) invokePreTool(toolCall map[string]any) map[string]any {
	entries := t.hookScripts[HookPreTool]
	if len(entries) == 0 {
		return nil
	}
	payload := map[string]any{
		"slot": HookPreTool,
		"tool_call": map[string]any{
			"id":    toolCall["id"],
			"name":  toolCall["name"],
			"input": t.normalizeToolArgs(toolCall),
		},
		"session_id": t.SessionID(),
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		reason := err.Error()
		return map[string]any{"blocked": true, "reason": reason}
	}
	if err != nil {
		return nil
	}
	if blocked, _ := result["block"].(bool); blocked {
		reason, _ := result["reason"].(string)
		if reason == "" {
			reason = "blocked by hook"
		}
		return map[string]any{"blocked": true, "reason": reason}
	}
	if args, ok := result["input"].(map[string]any); ok {
		toolCall["input"] = args
	}
	return nil
}

func (t *TurnOrchestrator) invokePostTool(toolCall map[string]any, toolResult string, isError bool) (string, bool) {
	entries := t.hookScripts[HookPostTool]
	if len(entries) == 0 {
		return toolResult, isError
	}
	payload := map[string]any{
		"slot": HookPostTool,
		"tool_call": map[string]any{
			"id":    toolCall["id"],
			"name":  toolCall["name"],
			"input": t.normalizeToolArgs(toolCall),
		},
		"result":     toolResult,
		"is_error":   isError,
		"session_id": t.SessionID(),
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked || err != nil {
		return toolResult, isError
	}
	newResult := toolResult
	newIsError := isError
	if v, ok := result["result"].(string); ok {
		newResult = v
	}
	if v, ok := result["is_error"].(bool); ok {
		newIsError = v
	}
	return newResult, newIsError
}

func (t *TurnOrchestrator) invokeShouldStop(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) *bool {
	entries := t.hookScripts[HookShouldStop]
	if len(entries) == 0 {
		return nil
	}
	lastRole := ""
	if len(contextRecords) > 0 {
		last := contextRecords[len(contextRecords)-1]
		if msg, _ := last["message"].(map[string]any); msg != nil {
			lastRole, _ = msg["role"].(string)
		}
	}
	payload := map[string]any{
		"slot":           HookShouldStop,
		"assistant_text": assistantText,
		"tool_results":   toolResults,
		"context_summary": map[string]any{
			"message_count": len(contextRecords),
			"last_role":     lastRole,
		},
		"session_id": t.SessionID(),
	}
	result, blocked, _ := InvokeHooks(entries, payload)
	if blocked {
		return nil
	}
	if stop, ok := result["stop"].(bool); ok {
		return &stop
	}
	return nil
}

// --- Tool execution ---

func (t *TurnOrchestrator) Abort() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancelCurrent == nil {
		return false
	}
	t.cancelCurrent()
	return true
}

func (t *TurnOrchestrator) beginTurnContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	t.mu.Lock()
	t.turnSeq++
	turnID := t.turnSeq
	t.cancelCurrent = cancel
	t.mu.Unlock()
	return ctx, func() {
		cancel()
		t.mu.Lock()
		if t.turnSeq == turnID {
			t.cancelCurrent = nil
		}
		t.mu.Unlock()
	}
}

func (t *TurnOrchestrator) appendAssistantFailure(stopReason, message string, diagnostics map[string]any) error {
	if strings.TrimSpace(message) == "" {
		message = stopReason
	}
	msg := map[string]any{
		"role":         "assistant",
		"content":      []any{map[string]any{"type": "text", "text": message}},
		"stopReason":   stopReason,
		"errorMessage": message,
	}
	if len(diagnostics) > 0 {
		msg["diagnostics"] = diagnostics
	}
	return t.eventLog.AppendMessage(msg)
}

func (t *TurnOrchestrator) executeToolCall(ctx context.Context, toolCall map[string]any) error {
	preResult := t.invokePreTool(toolCall)
	if preResult != nil {
		reason, _ := preResult["reason"].(string)
		if reason == "" {
			reason = "blocked"
		}
		id, _ := toolCall["id"].(string)
		return t.admitToolResult(id, reason, true)
	}

	name, _ := toolCall["name"].(string)
	name = strings.TrimSpace(name)
	if approved, reason, err := t.ensureToolApproved(ctx, toolCall, name); err != nil {
		return err
	} else if !approved {
		id, _ := toolCall["id"].(string)
		if reason == "" {
			reason = "tool call denied"
		}
		return t.admitToolResult(id, reason, true)
	}
	result := t.tools.Execute(ctx, name, t.normalizeToolArgs(toolCall))

	finalContent, finalIsError := t.invokePostTool(toolCall, result.Raw, result.IsError)

	id, _ := toolCall["id"].(string)
	return t.admitToolResult(id, finalContent, finalIsError)
}

func (t *TurnOrchestrator) ensureToolApproved(ctx context.Context, toolCall map[string]any, toolName string) (bool, string, error) {
	if t.tools == nil || !t.tools.RequiresApproval(toolName) {
		return true, "", nil
	}
	toolCallID, _ := toolCall["id"].(string)
	if strings.TrimSpace(toolCallID) == "" {
		return false, "", fmt.Errorf("tool call for %s is missing id", toolName)
	}
	if entry, ok := t.eventLog.ToolApprovalFor(toolCallID); ok {
		approved, _ := entry["approved"].(bool)
		reason, _ := entry["reason"].(string)
		return approved, reason, nil
	}
	if t.nextJSONEvent == nil || t.egress == nil {
		return false, "", fmt.Errorf("tool %s requires approval but no approval input is configured", toolName)
	}
	t.egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeToolApprovalRequest,
		"uuid":       runtime.NewUUID(),
		"session_id": t.SessionID(),
		"toolCallId": toolCallID,
		"toolName":   toolName,
		"input":      t.normalizeToolArgs(toolCall),
	})
	for {
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		evt, err := t.nextJSONEvent()
		if err != nil {
			return false, "", fmt.Errorf("waiting for tool approval: %w", err)
		}
		if evt.Type != contracts.IngressTypeToolApproval {
			return false, "", fmt.Errorf("expected tool_approval ingress while waiting for tool %s, got %s", toolName, evt.Type)
		}
		if strings.TrimSpace(evt.ToolCallID) != toolCallID {
			return false, "", fmt.Errorf("tool approval for %s does not match pending tool call %s", evt.ToolCallID, toolCallID)
		}
		if evt.Approved == nil {
			return false, "", fmt.Errorf("tool approval for %s missing approved", toolCallID)
		}
		if err := t.eventLog.AppendToolApproval(toolCallID, toolName, *evt.Approved, evt.Reason); err != nil {
			return false, "", err
		}
		if t.egress != nil {
			entries := t.eventLog.Entries()
			t.egress.OnEvent(entries[len(entries)-1])
		}
		return *evt.Approved, evt.Reason, nil
	}
}

// --- Main turn loop ---

// ExecuteTurn runs one full turn: provider call, tool dispatch loop, refresh/exit check.
// Returns true if the session should continue, false to stop.
func (t *TurnOrchestrator) ExecuteTurn() (bool, error) {
	ctx, endTurn := t.beginTurnContext()
	defer endTurn()

	for {
		if err := ctx.Err(); err != nil {
			if appendErr := t.appendAssistantFailure("aborted", err.Error(), map[string]any{"source": "kernel"}); appendErr != nil {
				return false, fmt.Errorf("append aborted assistant message: %w", appendErr)
			}
			return false, err
		}
		req, err := t.provider.BuildRequest()
		if err != nil {
			return false, fmt.Errorf("build request: %w", err)
		}

		reqMap := requestToMap(req)
		reqMap, err = t.invokePreProvider(reqMap)
		if err != nil {
			return false, err
		}

		finalReq := mapToRequest(reqMap)
		response, err := t.provider.NextResponse(ctx, finalReq)
		if err != nil {
			stopReason := "error"
			if ctx.Err() != nil {
				stopReason = "aborted"
			}
			if appendErr := t.appendAssistantFailure(stopReason, err.Error(), map[string]any{"source": "provider"}); appendErr != nil {
				return false, fmt.Errorf("append provider failure assistant message: %w", appendErr)
			}
			return false, contracts.NewProviderUnavailableError("%v", err)
		}

		// Build the message with metadata from the response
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

		// Append as a message entry. events.jsonl is the context source of truth,
		// so a failed append must fail the turn.
		if err := t.eventLog.AppendMessage(assistantMsg); err != nil {
			return false, fmt.Errorf("append assistant message: %w", err)
		}

		// Separate text blocks from tool_use blocks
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
			stripped := strings.TrimSpace(text)
			if stripped == "refresh" {
				return false, nil // Caller handles refresh
			}

			var toolResults []map[string]any
			hookStop := t.invokeShouldStop(text, toolResults, t.eventLog.Entries())
			if hookStop != nil {
				return !*hookStop, nil
			}
			return stripped != "exit", nil
		}

		var toolResultsForStop []map[string]any
		for _, tc := range toolCalls {
			if err := t.executeToolCall(ctx, tc); err != nil {
				return false, fmt.Errorf("append tool result: %w", err)
			}
			toolResultsForStop = append(toolResultsForStop, map[string]any{
				"id":   tc["id"],
				"name": tc["name"],
			})
		}
		// Continue the loop for another provider call with tool results
	}
}

func contentBlocksToRaw(blocks []contracts.ContentBlock) []any {
	raw := make([]any, len(blocks))
	for i, b := range blocks {
		rb := map[string]any{"type": b.Type}
		switch b.Type {
		case "text":
			rb["text"] = b.Text
		case "tool_use":
			rb["id"] = b.ID
			rb["name"] = b.Name
			if b.Input == nil {
				rb["input"] = map[string]any{}
			} else {
				rb["input"] = b.Input
			}
		default:
			if b.Text != "" {
				rb["text"] = b.Text
			}
		}
		raw[i] = rb
	}
	return raw
}

func requestToMap(req *contracts.ProviderRequest) map[string]any {
	data, _ := json.Marshal(req)
	var result map[string]any
	json.Unmarshal(data, &result)
	return result
}

func mapToRequest(m map[string]any) *contracts.ProviderRequest {
	data, _ := json.Marshal(m)
	var req contracts.ProviderRequest
	json.Unmarshal(data, &req)
	return &req
}

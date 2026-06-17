package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"relay-go/internal/contracts"
	"relay-go/internal/storage"
)

// TurnRunner manages the execution of a single turn: provider call, tool dispatch,
// refresh, and exit logic.
type TurnRunner struct {
	workspace         *Workspace
	eventLog          *storage.KernelEventLog
	provider          contracts.ProviderProtocol
	tools             *SessionToolRegistry
	refreshEnvBuilder func() map[string]string
	hookScripts       map[string][]HookEntry
	hookError         func(error)
	mu                sync.Mutex
	cancelCurrent     context.CancelFunc
	steerCurrent      context.CancelFunc
	steerCh           chan struct{}
	turnSeq           uint64
}

// NewTurnRunner creates a turn runner with discovered hook scripts.
func NewTurnRunner(
	workspace *Workspace,
	eventLog *storage.KernelEventLog,
	provider contracts.ProviderProtocol,
	tools *SessionToolRegistry,
	refreshEnvBuilder func() map[string]string,
) *TurnRunner {
	t := &TurnRunner{
		workspace:         workspace,
		eventLog:          eventLog,
		provider:          provider,
		tools:             tools,
		refreshEnvBuilder: refreshEnvBuilder,
		hookScripts:       make(map[string][]HookEntry),
	}

	for _, slot := range []string{HookSessionStart, HookUserPromptSubmit, HookPreTool, HookPostTool, HookShouldStop, HookPreCompact, HookSessionEnd} {
		scripts, _ := workspace.HookScripts(slot)
		t.hookScripts[slot] = scripts
	}
	return t
}

func (t *TurnRunner) SetHookErrorRecorder(record func(error)) {
	t.hookError = record
}

func (t *TurnRunner) recordHookError(err error) {
	if err != nil && t.hookError != nil {
		t.hookError(err)
	}
}

// SessionID returns the session identifier (the session directory name).
func (t *TurnRunner) SessionID() string {
	return filepath.Base(t.workspace.SessionDir)
}

func (t *TurnRunner) normalizeToolArgs(toolCall map[string]any) map[string]any {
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

func (t *TurnRunner) admitToolResult(toolCallID string, content string, isError bool) error {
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

type PromptSubmitResult struct {
	Prompt            string
	AdditionalContext string
	Blocked           bool
	Reason            string
}

func (t *TurnRunner) InvokeUserPromptSubmit(prompt string) PromptSubmitResult {
	result := PromptSubmitResult{Prompt: prompt}
	entries := t.hookScripts[HookUserPromptSubmit]
	if len(entries) == 0 {
		return result
	}
	payload := map[string]any{
		"hook_event_name": HookUserPromptSubmit,
		"session_id":      t.SessionID(),
		"cwd":             currentWorkingDir(),
		"prompt":          prompt,
	}
	hookResult, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		result.Blocked = true
		result.Reason = err.Error()
		return result
	}
	if err != nil {
		t.recordHookError(err)
	}
	if decision, _ := hookResult["decision"].(string); decision == "block" {
		result.Blocked = true
		result.Reason, _ = hookResult["reason"].(string)
		if result.Reason == "" {
			result.Reason = "blocked by hook"
		}
		return result
	}
	if updated, _ := hookResult["updatedPrompt"].(string); updated != "" {
		result.Prompt = updated
	}
	if specific, _ := hookResult["hookSpecificOutput"].(map[string]any); specific != nil {
		if additional, _ := specific["additionalContext"].(string); additional != "" {
			result.AdditionalContext = additional
		}
	}
	return result
}

func currentWorkingDir() string {
	cwd, _ := os.Getwd()
	return cwd
}

func (t *TurnRunner) invokePreTool(toolCall map[string]any) map[string]any {
	entries := matchingHookEntries(t.hookScripts[HookPreTool], fmt.Sprint(toolCall["name"]))
	if len(entries) == 0 {
		return nil
	}
	payload := map[string]any{
		"slot":            HookPreTool,
		"hook_event_name": HookPreTool,
		"session_id":      t.SessionID(),
		"cwd":             currentWorkingDir(),
		"tool_name":       toolCall["name"],
		"tool_input":      t.normalizeToolArgs(toolCall),
		"tool_call": map[string]any{
			"id":    toolCall["id"],
			"name":  toolCall["name"],
			"input": t.normalizeToolArgs(toolCall),
		},
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		reason := err.Error()
		return map[string]any{"blocked": true, "reason": reason}
	}
	if err != nil {
		t.recordHookError(err)
	}
	if blocked, _ := result["block"].(bool); blocked {
		reason, _ := result["reason"].(string)
		if reason == "" {
			reason = "blocked by hook"
		}
		return map[string]any{"blocked": true, "reason": reason}
	}
	if specific, _ := result["hookSpecificOutput"].(map[string]any); specific != nil {
		if decision, _ := specific["permissionDecision"].(string); isBlockingToolPermissionDecision(decision) {
			reason, _ := specific["permissionDecisionReason"].(string)
			if reason == "" {
				reason = "denied by hook"
			}
			return map[string]any{"blocked": true, "reason": reason}
		}
		if args, ok := specific["updatedInput"].(map[string]any); ok {
			toolCall["input"] = args
		}
	}
	if args, ok := result["input"].(map[string]any); ok {
		toolCall["input"] = args
	}
	return nil
}

func isBlockingToolPermissionDecision(decision string) bool {
	// Human approval is not a kernel-owned tool state. "ask" may be used by a
	// hook/caller contract, but only "deny" blocks execution inside the kernel.
	return decision == "deny"
}

func (t *TurnRunner) invokePostTool(toolCall map[string]any, toolResult string, isError bool) (string, bool, string) {
	entries := matchingHookEntries(t.hookScripts[HookPostTool], fmt.Sprint(toolCall["name"]))
	if len(entries) == 0 {
		return toolResult, isError, ""
	}
	payload := map[string]any{
		"slot":            HookPostTool,
		"hook_event_name": HookPostTool,
		"session_id":      t.SessionID(),
		"cwd":             currentWorkingDir(),
		"tool_name":       toolCall["name"],
		"tool_input":      t.normalizeToolArgs(toolCall),
		"tool_response":   toolResult,
		"is_error":        isError,
		"tool_call": map[string]any{
			"id":    toolCall["id"],
			"name":  toolCall["name"],
			"input": t.normalizeToolArgs(toolCall),
		},
		"result": toolResult,
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		return toolResult, isError, ""
	}
	if err != nil {
		t.recordHookError(err)
	}
	newResult := toolResult
	newIsError := isError
	additionalContext := ""
	if v, ok := result["result"].(string); ok {
		newResult = v
	}
	if v, ok := result["is_error"].(bool); ok {
		newIsError = v
	}
	if specific, _ := result["hookSpecificOutput"].(map[string]any); specific != nil {
		if v, ok := specific["updatedToolResponse"].(string); ok {
			newResult = v
		}
		if v, ok := specific["isError"].(bool); ok {
			newIsError = v
		}
		if v, ok := specific["additionalContext"].(string); ok {
			additionalContext = v
		}
	}
	return newResult, newIsError, additionalContext
}

func matchingHookEntries(entries []HookEntry, toolName string) []HookEntry {
	if len(entries) == 0 {
		return nil
	}
	var matched []HookEntry
	for _, entry := range entries {
		if hookMatchesTool(entry.Matcher, toolName) {
			matched = append(matched, entry)
		}
	}
	return matched
}

func hookMatchesTool(matcher, toolName string) bool {
	matcher = strings.TrimSpace(matcher)
	if matcher == "" {
		return true
	}
	for _, part := range strings.Split(matcher, "|") {
		if strings.TrimSpace(part) == toolName {
			return true
		}
	}
	return false
}

func (t *TurnRunner) invokeShouldStop(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) *bool {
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
		"slot":                HookShouldStop,
		"hook_event_name":     HookShouldStop,
		"session_id":          t.SessionID(),
		"cwd":                 currentWorkingDir(),
		"stop_hook_active":    false,
		"last_assistant_text": assistantText,
		"assistant_text":      assistantText,
		"tool_results":        toolResults,
		"context_summary": map[string]any{
			"message_count": len(contextRecords),
			"last_role":     lastRole,
		},
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		return nil
	}
	if err != nil {
		t.recordHookError(err)
	}
	if continued, ok := result["continue"].(bool); ok && !continued {
		stop := true
		return &stop
	}
	if decision, _ := result["decision"].(string); decision == "block" {
		stop := false
		return &stop
	}
	if stop, ok := result["stop"].(bool); ok {
		return &stop
	}
	return nil
}

// --- Tool execution ---

func (t *TurnRunner) Abort() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancelCurrent == nil {
		return false
	}
	t.cancelCurrent()
	return true
}

func (t *TurnRunner) Steer(content string) (map[string]any, bool, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, false, fmt.Errorf("steer content is empty")
	}

	t.mu.Lock()
	steerCancel := t.steerCurrent
	steerCh := t.steerCh
	running := t.cancelCurrent != nil
	t.mu.Unlock()
	if !running || steerCancel == nil || steerCh == nil {
		return nil, false, nil
	}

	if err := t.eventLog.AppendMessage(map[string]any{
		"role":    "user",
		"content": content,
	}); err != nil {
		return nil, true, err
	}
	entries := t.eventLog.Entries()
	entry := entries[len(entries)-1]
	steerCancel()
	select {
	case steerCh <- struct{}{}:
	default:
	}
	return entry, true, nil
}

func (t *TurnRunner) IsRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelCurrent != nil
}

func (t *TurnRunner) beginTurnContext() (context.Context, context.CancelFunc, <-chan struct{}, func(context.CancelFunc)) {
	ctx, cancel := context.WithCancel(context.Background())
	steerCh := make(chan struct{}, 1)
	t.mu.Lock()
	t.turnSeq++
	turnID := t.turnSeq
	t.cancelCurrent = cancel
	t.steerCh = steerCh
	t.mu.Unlock()
	setSteerCancel := func(cancel context.CancelFunc) {
		t.mu.Lock()
		if t.turnSeq == turnID {
			t.steerCurrent = cancel
		}
		t.mu.Unlock()
	}
	return ctx, func() {
		cancel()
		t.mu.Lock()
		if t.turnSeq == turnID {
			t.cancelCurrent = nil
			t.steerCurrent = nil
			t.steerCh = nil
		}
		t.mu.Unlock()
	}, steerCh, setSteerCancel
}

func (t *TurnRunner) appendAssistantFailure(stopReason, message string, diagnostics map[string]any) error {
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

func (t *TurnRunner) executeToolCall(ctx context.Context, toolCall map[string]any) error {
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
	result := t.tools.Execute(ctx, name, t.normalizeToolArgs(toolCall))

	finalContent, finalIsError, additionalContext := t.invokePostTool(toolCall, result.Raw, result.IsError)
	if strings.TrimSpace(additionalContext) != "" {
		if strings.TrimSpace(finalContent) == "" {
			finalContent = additionalContext
		} else {
			finalContent = finalContent + "\n" + additionalContext
		}
	}

	id, _ := toolCall["id"].(string)
	return t.admitToolResult(id, finalContent, finalIsError)
}

// --- Main turn loop ---

// ExecuteTurn runs one full turn: provider call, tool dispatch loop, refresh/exit check.
// Returns true if the session should continue, false to stop.
func (t *TurnRunner) ExecuteTurn() (bool, error) {
	ctx, endTurn, steerCh, setSteerCancel := t.beginTurnContext()
	defer endTurn()

providerLoop:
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

		stepCtx, stepCancel := context.WithCancel(ctx)
		setSteerCancel(stepCancel)
		response, err := t.provider.NextResponse(stepCtx, req)
		stepCancel()
		setSteerCancel(nil)
		if err != nil {
			if stepCtx.Err() != nil && ctx.Err() == nil {
				select {
				case <-steerCh:
					continue
				default:
				}
			}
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
			stepCtx, stepCancel := context.WithCancel(ctx)
			setSteerCancel(stepCancel)
			err := t.executeToolCall(stepCtx, tc)
			stepCancel()
			setSteerCancel(nil)
			if err != nil {
				if stepCtx.Err() != nil && ctx.Err() == nil {
					select {
					case <-steerCh:
						continue providerLoop
					default:
					}
				}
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

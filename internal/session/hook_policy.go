package session

import (
	"fmt"
	"strings"
)

type ToolPolicyResult struct {
	Blocked bool
	Reason  string
}

type ToolResultPatch struct {
	Content           string
	IsError           bool
	AdditionalContext string
}

type PromptSubmitResult struct {
	Prompt            string
	AdditionalContext string
	Blocked           bool
	Reason            string
}

type TurnPolicy interface {
	UserPromptSubmit(prompt string) PromptSubmitResult
	BeforeTool(toolCall map[string]any) ToolPolicyResult
	AfterTool(toolCall map[string]any, toolResult string, isError bool) ToolResultPatch
	AfterAssistantText(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) bool
	ShouldStop(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) *bool
}

type hookTurnPolicy struct {
	sessionID      string
	hookScripts    map[string][]HookEntry
	hookError      func(error)
	normalizeArgs  func(map[string]any) map[string]any
	currentWorkDir func() string
}

func (p *hookTurnPolicy) UserPromptSubmit(prompt string) PromptSubmitResult {
	result := PromptSubmitResult{Prompt: prompt}
	entries := p.hookScripts[HookUserPromptSubmit]
	if len(entries) == 0 {
		return result
	}
	payload := map[string]any{
		"hook_event_name": HookUserPromptSubmit,
		"session_id":      p.sessionID,
		"cwd":             p.cwd(),
		"prompt":          prompt,
	}
	hookResult, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		result.Blocked = true
		result.Reason = err.Error()
		return result
	}
	p.recordHookError(err)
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

func (p *hookTurnPolicy) BeforeTool(toolCall map[string]any) ToolPolicyResult {
	entries := matchingHookEntries(p.hookScripts[HookPreTool], fmt.Sprint(toolCall["name"]))
	if len(entries) == 0 {
		return ToolPolicyResult{}
	}
	payload := map[string]any{
		"slot":            HookPreTool,
		"hook_event_name": HookPreTool,
		"session_id":      p.sessionID,
		"cwd":             p.cwd(),
		"tool_name":       toolCall["name"],
		"tool_input":      p.normalizeArgs(toolCall),
		"tool_call": map[string]any{
			"id":    toolCall["id"],
			"name":  toolCall["name"],
			"input": p.normalizeArgs(toolCall),
		},
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		return ToolPolicyResult{Blocked: true, Reason: err.Error()}
	}
	p.recordHookError(err)
	if blocked, _ := result["block"].(bool); blocked {
		reason, _ := result["reason"].(string)
		if reason == "" {
			reason = "blocked by hook"
		}
		return ToolPolicyResult{Blocked: true, Reason: reason}
	}
	if specific, _ := result["hookSpecificOutput"].(map[string]any); specific != nil {
		if decision, _ := specific["permissionDecision"].(string); isBlockingToolPermissionDecision(decision) {
			reason, _ := specific["permissionDecisionReason"].(string)
			if reason == "" {
				reason = "denied by hook"
			}
			return ToolPolicyResult{Blocked: true, Reason: reason}
		}
		if args, ok := specific["updatedInput"].(map[string]any); ok {
			toolCall["input"] = args
		}
	}
	if args, ok := result["input"].(map[string]any); ok {
		toolCall["input"] = args
	}
	return ToolPolicyResult{}
}

func (p *hookTurnPolicy) AfterTool(toolCall map[string]any, toolResult string, isError bool) ToolResultPatch {
	entries := matchingHookEntries(p.hookScripts[HookPostTool], fmt.Sprint(toolCall["name"]))
	if len(entries) == 0 {
		return ToolResultPatch{Content: toolResult, IsError: isError}
	}
	payload := map[string]any{
		"slot":            HookPostTool,
		"hook_event_name": HookPostTool,
		"session_id":      p.sessionID,
		"cwd":             p.cwd(),
		"tool_name":       toolCall["name"],
		"tool_input":      p.normalizeArgs(toolCall),
		"tool_response":   toolResult,
		"is_error":        isError,
		"tool_call": map[string]any{
			"id":    toolCall["id"],
			"name":  toolCall["name"],
			"input": p.normalizeArgs(toolCall),
		},
		"result": toolResult,
	}
	result, blocked, err := InvokeHooks(entries, payload)
	if blocked {
		return ToolResultPatch{Content: toolResult, IsError: isError}
	}
	p.recordHookError(err)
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
	return ToolResultPatch{Content: newResult, IsError: newIsError, AdditionalContext: additionalContext}
}

func (p *hookTurnPolicy) ShouldStop(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) *bool {
	entries := p.hookScripts[HookShouldStop]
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
		"session_id":          p.sessionID,
		"cwd":                 p.cwd(),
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
	p.recordHookError(err)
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

func (p *hookTurnPolicy) AfterAssistantText(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) bool {
	stripped := strings.TrimSpace(assistantText)
	if stripped == "refresh" {
		return false
	}
	hookStop := p.ShouldStop(assistantText, toolResults, contextRecords)
	if hookStop != nil {
		return !*hookStop
	}
	return stripped != "exit"
}

func (p *hookTurnPolicy) cwd() string {
	if p.currentWorkDir != nil {
		return p.currentWorkDir()
	}
	return currentWorkingDir()
}

func (p *hookTurnPolicy) recordHookError(err error) {
	if err != nil && p.hookError != nil {
		p.hookError(err)
	}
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

func isBlockingToolPermissionDecision(decision string) bool {
	// Human approval is not a kernel-owned tool state. "ask" may be used by a
	// hook/caller contract, but only "deny" blocks execution inside the kernel.
	return decision == "deny"
}

package session

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"relay/internal/contracts"
	"relay/internal/ipc"
)

// Hook slot names.
const (
	HookUserPromptSubmit = "UserPromptSubmit"
	HookPreTool          = "PreToolUse"
	HookPostTool         = "PostToolUse"
	HookShouldStop       = "Stop"
	HookPreCompact       = "PreCompact"
	HookSessionStart     = "SessionStart"
	HookSessionEnd       = "SessionEnd"
)

// Default hook configuration values.
const (
	DefaultHookTimeoutSec = 30.0
	DefaultHookOnFail     = "ignore"
)

// HookEntry is a discovered hook process with its configuration.
type HookEntry struct {
	Name    string
	BaseDir string
	Process contracts.ProcessSpec
	OnFail  string
	Timeout float64
	Order   int
	Matcher string
}

// HookExecutionError indicates a hook script failure.
type HookExecutionError struct {
	Slot   string
	Script string
	Reason string
}

func (e *HookExecutionError) Error() string {
	return fmt.Sprintf("hook %s [%s]: %s", e.Slot, e.Script, e.Reason)
}

type HookAdvisoryError struct {
	Errors []*HookExecutionError
}

func (e *HookAdvisoryError) Error() string {
	if e == nil || len(e.Errors) == 0 {
		return ""
	}
	parts := make([]string, 0, len(e.Errors))
	for _, hookErr := range e.Errors {
		parts = append(parts, hookErr.Error())
	}
	return strings.Join(parts, "; ")
}

// InvokeHooks runs a chain of hook scripts, passing the result of each as input to the next.
// Returns:
//   - merged payload on success (or partial merge if a hook with onFail=ignore failed)
//   - blocked=true when a hook with onFail=block fails and the operation should abort
//   - err is set both for blocked failures and advisory (ignore) failures
func InvokeHooks(entries []HookEntry, payload map[string]any) (map[string]any, bool, error) {
	current := payload
	invoker := &ipc.SubprocessInvoker{}
	var advisory []*HookExecutionError

	for _, layer := range hookLayers(entries) {
		layerResults, layerAdvisory, blocked, err := invokeHookLayer(invoker, layer, current)
		if blocked || err != nil {
			return nil, blocked, err
		}
		advisory = append(advisory, layerAdvisory...)
		merged, mergeAdvisory, err := mergeHookLayer(current, layerResults)
		if err != nil {
			return nil, true, err
		}
		advisory = append(advisory, mergeAdvisory...)
		current = merged
	}
	if len(advisory) > 0 {
		return current, false, &HookAdvisoryError{Errors: advisory}
	}
	return current, false, nil
}

func invokeHookLayer(invoker *ipc.SubprocessInvoker, layer []HookEntry, payload map[string]any) ([]hookResult, []*HookExecutionError, bool, error) {
	resultCh := make(chan hookInvocationResult, len(layer))
	for _, entry := range layer {
		entry := entry
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(),
				time.Duration(entry.Timeout*float64(time.Second)))
			defer cancel()
			result, err := invoker.Invoke(ctx, entry.Process.Argv(entry.BaseDir), payload, ipc.InvokeOptions{
				CWD: entry.Process.WorkingDir(entry.BaseDir),
				Env: entry.Process.EnvPairs(nil),
			})
			resultCh <- hookInvocationResult{Entry: entry, Payload: result, Err: err}
		}()
	}

	var layerResults []hookResult
	var advisory []*HookExecutionError
	for range layer {
		invoked := <-resultCh
		if invoked.Err != nil {
			hookErr := &HookExecutionError{
				Slot:   hookSlotName(payload),
				Script: invoked.Entry.Name,
				Reason: invoked.Err.Error(),
			}
			if invoked.Entry.OnFail == "block" {
				return nil, nil, true, hookErr
			}
			advisory = append(advisory, hookErr)
			continue
		}
		if invoked.Payload == nil {
			hookErr := &HookExecutionError{
				Slot:   hookSlotName(payload),
				Script: invoked.Entry.Name,
				Reason: "hook must return a JSON object",
			}
			if invoked.Entry.OnFail == "block" {
				return nil, nil, true, hookErr
			}
			advisory = append(advisory, hookErr)
			continue
		}
		layerResults = append(layerResults, hookResult{Entry: invoked.Entry, Payload: invoked.Payload})
	}
	sort.SliceStable(layerResults, func(i, j int) bool {
		return layerResults[i].Entry.Name < layerResults[j].Entry.Name
	})
	return layerResults, advisory, false, nil
}

type hookInvocationResult struct {
	Entry   HookEntry
	Payload map[string]any
	Err     error
}

type hookResult struct {
	Entry   HookEntry
	Payload map[string]any
}

func hookLayers(entries []HookEntry) [][]HookEntry {
	if len(entries) == 0 {
		return nil
	}
	sorted := append([]HookEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Order == sorted[j].Order {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].Order < sorted[j].Order
	})
	var layers [][]HookEntry
	for _, entry := range sorted {
		if len(layers) == 0 || layers[len(layers)-1][0].Order != entry.Order {
			layers = append(layers, []HookEntry{entry})
			continue
		}
		layers[len(layers)-1] = append(layers[len(layers)-1], entry)
	}
	return layers
}

func mergeHookLayer(base map[string]any, results []hookResult) (map[string]any, []*HookExecutionError, error) {
	merged := shallowCopyMap(base)
	if len(results) == 0 {
		return merged, nil, nil
	}
	writers := make(map[string]string)
	var contextParts []namedHookValue
	var advisory []*HookExecutionError
	for _, result := range results {
		for key, value := range result.Payload {
			if key == "continue" {
				if continued, ok := value.(bool); ok && !continued {
					merged["continue"] = false
				} else if _, exists := merged["continue"]; !exists {
					merged["continue"] = value
				}
				continue
			}
			if key == "decision" {
				merged["decision"] = mergeHookDecision(merged["decision"], value)
				continue
			}
			if key == "hookSpecificOutput" {
				obj, ok := value.(map[string]any)
				if !ok {
					return nil, nil, &HookExecutionError{Slot: hookSlotName(base), Script: result.Entry.Name, Reason: "hookSpecificOutput must be an object"}
				}
				existing, _ := merged["hookSpecificOutput"].(map[string]any)
				next := shallowCopyMap(existing)
				for subKey, subValue := range obj {
					if subKey == "additionalContext" {
						if text, _ := subValue.(string); strings.TrimSpace(text) != "" {
							contextParts = append(contextParts, namedHookValue{Name: result.Entry.Name, Value: text})
						}
						continue
					}
					if subKey == "permissionDecision" {
						next[subKey] = mergePermissionDecision(next[subKey], subValue)
						continue
					}
					field := "hookSpecificOutput." + subKey
					if previous := writers[field]; previous != "" {
						advisory = append(advisory, &HookExecutionError{
							Slot: hookSlotName(base), Script: result.Entry.Name,
							Reason: fmt.Sprintf("field %s already set by hook %s, keeping first value", field, previous),
						})
						continue
					}
					writers[field] = result.Entry.Name
					next[subKey] = subValue
				}
				merged["hookSpecificOutput"] = next
				continue
			}
			if isHookDataRewriteField(key) {
				if previous := writers[key]; previous != "" {
					advisory = append(advisory, &HookExecutionError{
						Slot: hookSlotName(base), Script: result.Entry.Name,
						Reason: fmt.Sprintf("field %s already set by hook %s, keeping first value", key, previous),
					})
					continue
				}
				writers[key] = result.Entry.Name
			}
			merged[key] = value
		}
	}
	if len(contextParts) > 0 {
		sort.SliceStable(contextParts, func(i, j int) bool {
			return contextParts[i].Name < contextParts[j].Name
		})
		existing, _ := merged["hookSpecificOutput"].(map[string]any)
		next := shallowCopyMap(existing)
		var parts []string
		if existingText, _ := next["additionalContext"].(string); strings.TrimSpace(existingText) != "" {
			parts = append(parts, existingText)
		}
		for _, part := range contextParts {
			parts = append(parts, part.Value)
		}
		next["additionalContext"] = strings.Join(parts, "\n")
		merged["hookSpecificOutput"] = next
	}
	return merged, advisory, nil
}

type namedHookValue struct {
	Name  string
	Value string
}

func mergePermissionDecision(current any, next any) any {
	currentDecision, _ := current.(string)
	nextDecision, _ := next.(string)
	if hookDecisionRank(nextDecision) > hookDecisionRank(currentDecision) {
		return next
	}
	return current
}

func mergeHookDecision(current any, next any) any {
	currentDecision, _ := current.(string)
	nextDecision, _ := next.(string)
	if nextDecision == "block" {
		return next
	}
	if currentDecision != "" {
		return current
	}
	return next
}

func hookDecisionRank(decision string) int {
	switch decision {
	case "deny", "block":
		return 3
	case "ask":
		return 2
	case "allow":
		return 1
	default:
		return 0
	}
}

func isHookDataRewriteField(key string) bool {
	switch key {
	case "updatedPrompt", "summaryPrompt", "handoffTemplate", "summary", "input", "result", "is_error":
		return true
	default:
		return false
	}
}

func shallowCopyMap(values map[string]any) map[string]any {
	copied := make(map[string]any)
	for key, value := range values {
		copied[key] = value
	}
	return copied
}

func hookSlotName(payload map[string]any) string {
	if value, ok := payload["hook_event_name"]; ok {
		return fmt.Sprintf("%v", value)
	}
	return fmt.Sprintf("%v", payload["slot"])
}

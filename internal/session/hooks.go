package session

import (
	"context"
	"fmt"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/ipc"
)

// Hook slot names.
const (
	HookPreProvider = "pre_provider"
	HookPreTool     = "pre_tool"
	HookPostTool    = "post_tool"
	HookShouldStop  = "should_stop"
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

// InvokeHooks runs a chain of hook scripts, passing the result of each as input to the next.
// Returns:
//   - merged payload on success (or partial merge if a hook with onFail=ignore failed)
//   - blocked=true when a hook with onFail=block fails and the operation should abort
//   - err is set both for blocked failures and advisory (ignore) failures
func InvokeHooks(entries []HookEntry, payload map[string]any) (map[string]any, bool, error) {
	current := payload
	invoker := &ipc.SubprocessInvoker{}

	for _, entry := range entries {
		ctx, cancel := context.WithTimeout(context.Background(),
			time.Duration(entry.Timeout*float64(time.Second)))
		result, err := invoker.Invoke(ctx, entry.Process.Argv(entry.BaseDir), current, ipc.InvokeOptions{
			CWD: entry.Process.WorkingDir(entry.BaseDir),
			Env: entry.Process.EnvPairs(nil),
		})
		cancel()

		if err != nil {
			hookErr := &HookExecutionError{
				Slot:   fmt.Sprintf("%v", current["slot"]),
				Script: entry.Name,
				Reason: err.Error(),
			}
			if entry.OnFail == "block" {
				return nil, true, hookErr
			}
			continue
		}
		if result == nil {
			hookErr := &HookExecutionError{
				Slot:   fmt.Sprintf("%v", current["slot"]),
				Script: entry.Name,
				Reason: "hook must return a JSON object",
			}
			if entry.OnFail == "block" {
				return nil, true, hookErr
			}
			continue
		}

		// Merge: result overrides payload keys
		merged := make(map[string]any)
		for k, v := range current {
			merged[k] = v
		}
		for k, v := range result {
			merged[k] = v
		}
		current = merged
	}
	return current, false, nil
}

package session

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"relay/ext/compiler"
	"relay/ext/driver"
	"relay/ext/hooks"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/internal/trace"
)

// TurnError carries structured error details returned by a failed turn.
type TurnError struct {
	Code         string
	Message      string
	Retryable    bool
	RetryAfterMs int
}

func (e *TurnError) Error() string { return e.Message }

// TurnResult summarizes the outcome of a single Host.RunTurn invocation.
type TurnResult struct {
	Status           string // "completed" | "aborted" | "error"
	InTokens         int
	OutTokens        int
	CacheReadTokens  int
	CacheWriteTokens int
	Err              *TurnError
}

// FormatUsage formats non-zero token counts (including prompt-cache read/write
// counters when present) into a compact status summary.
func (r TurnResult) FormatUsage() string {
	return FormatUsageLine(r.InTokens, r.OutTokens, r.CacheReadTokens, r.CacheWriteTokens)
}

// FormatUsageLine formats input/output and optional cache read/write token counts.
func FormatUsageLine(inTok, outTok, cacheRead, cacheWrite int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "in=%d out=%d", inTok, outTok)
	if cacheRead > 0 {
		fmt.Fprintf(&b, " cache_read=%d", cacheRead)
	}
	if cacheWrite > 0 {
		fmt.Fprintf(&b, " cache_write=%d", cacheWrite)
	}
	return b.String()
}

// TurnCallbacks defines the frontend projection hooks invoked during RunTurn.
// All fields are optional.
type TurnCallbacks struct {
	// OnRetry is called before sleeping on a retryable provider error.
	OnRetry func(attempt, maxRetries int, code string, wait time.Duration)
	// OnToolsStart is called when awaiting_tool arrives, before hooks/approvals/execution.
	OnToolsStart func(calls []trace.Block)
	// RequestApproval gates side-effecting tool calls after pre_tool_use hooks pass.
	RequestApproval runtime.ApprovalFunc
	// OnToolProgress receives incremental tool output chunks.
	OnToolProgress func(callID, toolName, chunk string)
	// OnToolsDone is called after tool execution completes and before nested AGENTS.md
	// context blocks are appended to tool results for the model.
	OnToolsDone func(calls []trace.Block, results []trace.Block, aborted bool)
	// OnAfterTools is called after tool results are appended and before the next model step.
	OnAfterTools func()
	// OnBeforeEnd is called when a step ends without awaiting_tool (completed/aborted).
	OnBeforeEnd func(end rpcclient.TurnEnd)
	// OnHookWarning receives non-fatal stderr warnings from post_tool_use / turn_end hooks.
	OnHookWarning func(warning string)
	// OnContextOverflow is invoked at most once per turn when a step fails with
	// context_overflow before emitting any output. Returning ok=true with a
	// non-empty summary appends a compaction record and retries the step.
	OnContextOverflow func(ctx context.Context) (summary, firstKeptID string, ok bool)
	// OnCompacted is notified after an automatic context_overflow compaction succeeds.
	OnCompacted func(firstKeptID string)
}

// Host encapsulates the shared Layer 2 runtime dependencies for a single agent session.
type Host struct {
	SessionDir   string
	WorkDir      string
	RPC          *rpcclient.Client
	Registry     *runtime.Registry
	Hooks        *hooks.Runner
	NestedAgents *compiler.NestedAgentsTracker
}

func (h *Host) workDirAbs() string {
	wd := strings.TrimSpace(h.WorkDir)
	if wd == "" {
		wd = "."
	}
	if abs, err := filepath.Abs(wd); err == nil {
		return abs
	}
	return wd
}

// EffectiveApprover composes pre_tool_use hooks ahead of the frontend's approval callback.
func (h *Host) EffectiveApprover(approve runtime.ApprovalFunc) runtime.ApprovalFunc {
	if h.Hooks == nil || !h.Hooks.HasPreToolUse() {
		return approve
	}
	cwdAbs := h.workDirAbs()
	return func(ctx context.Context, call trace.Block) (bool, string) {
		ok, reason := h.Hooks.RunPreToolUse(ctx, hooks.Event{
			SessionDir: h.SessionDir,
			Cwd:        cwdAbs,
			ToolName:   call.Name,
			ToolInput:  call.Input,
		})
		if !ok {
			return false, reason
		}
		if approve != nil {
			return approve(ctx, call)
		}
		return true, ""
	}
}

// RunTurn appends user blocks, drives the rpcclient Run/WaitTurnEnd + awaiting_tool
// loop with optional retries, executes Layer 2 hooks and nested AGENTS.md injection,
// and returns the final TurnResult.
func (h *Host) RunTurn(ctx context.Context, blocks []trace.Block, retry *driver.RetryPolicy, cb TurnCallbacks) TurnResult {
	if len(blocks) == 1 && blocks[0].Type == trace.BlockText {
		if err := h.RPC.AppendUser(blocks[0].Text); err != nil {
			return TurnResult{Status: "error", Err: &TurnError{Message: err.Error()}}
		}
	} else if len(blocks) > 0 {
		if err := h.RPC.AppendBlocks(blocks); err != nil {
			return TurnResult{Status: "error", Err: &TurnError{Message: err.Error()}}
		}
	}

	var maxRetries int
	var retryBase, retryMax time.Duration
	if retry != nil {
		maxRetries, retryBase, retryMax = retry.Normalized()
	}

	res := TurnResult{Status: "completed"}
	retries := 0
	compactedOnce := false
	for {
		h.RPC.ClearLastError()
		if err := h.RPC.Run(); err != nil {
			res.Status = "error"
			res.Err = &TurnError{Message: err.Error()}
			break
		}
		end := h.RPC.WaitTurnEnd()
		if end.Status == "aborted" {
			if cb.OnBeforeEnd != nil {
				cb.OnBeforeEnd(end)
			}
			res.Status = "aborted"
			break
		}
		if end.Status == "closed" {
			res.Status = "error"
			res.Err = &TurnError{Message: "relay rpc exited unexpectedly"}
			break
		}
		if end.Status == "error" {
			code, retryable, retryAfterMs := h.RPC.LastError()
			msg := ""
			if end.Error != nil {
				msg = *end.Error
			}
			if msg == "" {
				msg = "provider error"
			}
			if driver.IsContextOverflow(code, msg) && !h.RPC.StepSawOutput() && !compactedOnce && cb.OnContextOverflow != nil {
				if summary, firstKeptID, ok := cb.OnContextOverflow(ctx); ok && strings.TrimSpace(summary) != "" {
					if err := h.RPC.AppendCompaction(summary, firstKeptID); err == nil {
						compactedOnce = true
						retries = 0
						if cb.OnCompacted != nil {
							cb.OnCompacted(firstKeptID)
						}
						continue
					}
				}
			}
			if retry != nil && retryable && !h.RPC.StepSawOutput() && retries < maxRetries {
				delay := driver.RetryDelay(retryBase, retryMax, retries, retryAfterMs)
				if retryAfterMs <= 0 && delay > 0 {
					delay += time.Duration(time.Now().UnixNano() % int64(delay/4+1))
				}
				retries++
				if cb.OnRetry != nil {
					cb.OnRetry(retries, maxRetries, code, delay)
				}
				if driver.SleepContext(ctx, delay) {
					continue
				}
				res.Status = "aborted"
				break
			}
			res.Status = "error"
			res.Err = &TurnError{
				Code:         code,
				Message:      msg,
				Retryable:    retryable,
				RetryAfterMs: retryAfterMs,
			}
			break
		}
		retries = 0
		if end.Status != "awaiting_tool" || len(end.PendingToolUses) == 0 {
			if cb.OnBeforeEnd != nil {
				cb.OnBeforeEnd(end)
			}
			if ctx.Err() != nil {
				res.Status = "aborted"
			}
			break
		}

		aborted, err := h.executeTools(ctx, end.PendingToolUses, cb)
		if err != nil {
			res.Status = "error"
			res.Err = &TurnError{Message: err.Error()}
			break
		}
		if aborted || ctx.Err() != nil {
			res.Status = "aborted"
			break
		}
		if cb.OnAfterTools != nil {
			cb.OnAfterTools()
		}
	}

	u := h.RPC.TakeUsageDetail()
	res.InTokens, res.OutTokens, res.CacheReadTokens, res.CacheWriteTokens = u.Input, u.Output, u.CacheRead, u.CacheWrite
	if h.Hooks != nil {
		_, leaf := h.RPC.Status()
		hookCtx := context.Background()
		if ctx.Err() == nil {
			hookCtx = ctx
		}
		for _, w := range h.Hooks.RunTurnEnd(hookCtx, hooks.Event{
			SessionDir:   h.SessionDir,
			Cwd:          h.workDirAbs(),
			Status:       res.Status,
			ActiveLeafID: leaf,
		}) {
			if cb.OnHookWarning != nil {
				cb.OnHookWarning(w)
			}
		}
	}
	return res
}

func (h *Host) executeTools(ctx context.Context, calls []trace.Block, cb TurnCallbacks) (bool, error) {
	if cb.OnToolsStart != nil {
		cb.OnToolsStart(calls)
	}
	results, aborted := h.Registry.Execute(ctx, calls, h.EffectiveApprover(cb.RequestApproval), cb.OnToolProgress)
	if cb.OnToolsDone != nil {
		cb.OnToolsDone(calls, results, aborted)
	}

	if !aborted {
		byID := make(map[string]trace.Block, len(calls))
		for _, c := range calls {
			byID[c.ID] = c
		}
		cwdAbs := h.workDirAbs()
		for i := range results {
			r := &results[i]
			call := byID[r.ToolUseID]
			if extra := h.NestedAgents.DiscoverForToolCall(call.Name, call.Input); extra != "" {
				r.Content = strings.TrimRight(r.Content, "\n") + "\n\n" + extra
			}
			if h.Hooks != nil {
				for _, w := range h.Hooks.RunPostToolUse(ctx, hooks.Event{
					SessionDir: h.SessionDir,
					Cwd:        cwdAbs,
					ToolName:   call.Name,
					ToolInput:  call.Input,
					IsError:    r.IsError,
					Output:     ClipRunes(r.Content, 4096),
				}) {
					if cb.OnHookWarning != nil {
						cb.OnHookWarning(w)
					}
				}
			}
		}
	}

	if ctx.Err() != nil && aborted {
		// Best-effort pair interrupted tools if RPC is still alive.
		_ = h.RPC.AppendTool(results)
		return true, nil
	}
	return aborted, h.RPC.AppendTool(results)
}

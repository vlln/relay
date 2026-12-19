package driver

import (
	"context"
	"sync"

	"relay/pkg/relay"
)

// ReplayPolicy controls how Driver handles a dangling tool_use call left by a
// prior process crash or restart. The zero value ("") is equivalent to ReplayNever.
type ReplayPolicy string

const (
	// ReplayNever (default) never re-executes a dangling tool call on recovery;
	// instead it injects an "interrupted, outcome unknown" tool_result so the
	// agent decides whether to retry or inspect state first.
	ReplayNever ReplayPolicy = "never"

	// ReplaySafe allows Driver to automatically re-execute a dangling tool call
	// on recovery (intended for strictly idempotent/read-only tools).
	ReplaySafe ReplayPolicy = "safe"
)

const defaultInterruptedReason = "tool execution interrupted before completion; outcome unknown (replay policy: never)"

// ToolPolicy declares optional Layer 1 execution and crash-recovery semantics
// for a tool name. Its zero value is maximally conservative: serial exclusive
// execution (ParallelSafe: false) and no automatic crash replay (Replay: ReplayNever).
type ToolPolicy struct {
	ParallelSafe bool         // allow concurrent execution with adjacent ParallelSafe calls
	Replay       ReplayPolicy // "" or "never" (default) vs "safe"
}

// ToolHandler executes a single tool_use block and returns its matching tool_result block.
type ToolHandler func(ctx context.Context, call relay.Block) relay.Block

// RecoveryReport summarizes the outcome of policy-driven crash recovery.
type RecoveryReport struct {
	Total       int
	Replayed    int
	Interrupted int
}

func resolveToolPolicy(policies map[string]ToolPolicy, name string) ToolPolicy {
	if len(policies) == 0 {
		return ToolPolicy{}
	}
	return policies[name]
}

func cloneToolPolicies(in map[string]ToolPolicy) map[string]ToolPolicy {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]ToolPolicy, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// execCallsWithPolicy schedules a batch of tool_use blocks honoring per-tool
// ParallelSafe barriers while preserving the exact original call order.
// Contiguous runs of ParallelSafe tools execute concurrently; any non-ParallelSafe
// tool acts as a strict serial barrier.
func execCallsWithPolicy(ctx context.Context, calls []relay.Block, policies map[string]ToolPolicy, handler ToolHandler) []relay.Block {
	out := make([]relay.Block, len(calls))
	for i := 0; i < len(calls); {
		if !resolveToolPolicy(policies, calls[i].Name).ParallelSafe {
			out[i] = handler(ctx, calls[i])
			i++
			continue
		}
		j := i + 1
		for j < len(calls) && resolveToolPolicy(policies, calls[j].Name).ParallelSafe {
			j++
		}
		if j-i == 1 {
			out[i] = handler(ctx, calls[i])
		} else {
			var wg sync.WaitGroup
			wg.Add(j - i)
			for k := i; k < j; k++ {
				idx := k
				call := calls[idx]
				go func() {
					defer wg.Done()
					out[idx] = handler(ctx, call)
				}()
			}
			wg.Wait()
		}
		i = j
	}
	return out
}

func (d *Driver) singleToolHandler() ToolHandler {
	if d.tool != nil {
		return d.tool
	}
	if d.tools != nil {
		return func(ctx context.Context, call relay.Block) relay.Block {
			res := d.tools(ctx, []relay.Block{call})
			if len(res) > 0 {
				return res[0]
			}
			return relay.Block{
				Type:      "tool_result",
				ToolUseID: call.ID,
				Content:   "tool executor returned empty result",
				IsError:   true,
			}
		}
	}
	return nil
}

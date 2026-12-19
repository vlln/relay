package driver

import (
	"context"
	"sync"

	"relay/pkg/relay"
)

// DefaultMaxParallelTools is the default upper bound on concurrent ParallelSafe
// tool executions within a single wave when OpenOptions.MaxParallelTools is 0.
const DefaultMaxParallelTools = 8

const defaultInterruptedReason = "tool execution interrupted before completion; outcome unknown (replay_safe=false)"

// ToolPolicy declares optional Layer 1 execution and crash-recovery semantics
// for a tool name. Its zero value is maximally conservative (fail-closed):
// serial exclusive execution (ParallelSafe: false) and no automatic crash
// replay (ReplaySafe: false).
type ToolPolicy struct {
	ParallelSafe bool // allow concurrent execution with adjacent ParallelSafe calls
	ReplaySafe   bool // allow automatic re-execution on crash recovery (idempotent tools only)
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

// normalizeMaxParallel resolves OpenOptions.MaxParallelTools:
//   - 0  -> DefaultMaxParallelTools (8)
//   - >0 -> explicit cap (1 forces strict serial execution)
//   - <0 -> 0 (unbounded within a ParallelSafe wave)
func normalizeMaxParallel(n int) int {
	if n == 0 {
		return DefaultMaxParallelTools
	}
	if n < 0 {
		return 0
	}
	return n
}

// execCallsWithPolicy schedules a batch of tool_use blocks honoring per-tool
// ParallelSafe barriers and maxParallel concurrency cap while preserving the
// exact original call order.
func execCallsWithPolicy(ctx context.Context, calls []relay.Block, policies map[string]ToolPolicy, maxParallel int, handler ToolHandler) []relay.Block {
	limit := normalizeMaxParallel(maxParallel)
	out := make([]relay.Block, len(calls))
	for i := 0; i < len(calls); {
		if limit == 1 || !resolveToolPolicy(policies, calls[i].Name).ParallelSafe {
			out[i] = handler(ctx, calls[i])
			i++
			continue
		}
		j := i + 1
		for j < len(calls) && resolveToolPolicy(policies, calls[j].Name).ParallelSafe {
			j++
		}
		waveLen := j - i
		if waveLen == 1 {
			out[i] = handler(ctx, calls[i])
		} else {
			var sem chan struct{}
			if limit > 0 && waveLen > limit {
				sem = make(chan struct{}, limit)
			}
			var wg sync.WaitGroup
			wg.Add(waveLen)
			for k := i; k < j; k++ {
				idx := k
				call := calls[idx]
				if sem != nil {
					sem <- struct{}{}
				}
				go func() {
					defer wg.Done()
					if sem != nil {
						defer func() { <-sem }()
					}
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

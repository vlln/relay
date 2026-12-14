// Package kernel implements the Kolmogorov-minimal Relay v2 execution state machine:
// 4 verbs (append, run, abort, checkout), ordered Mailbox with Step-boundary atomicity,
// and abort trace balancing.
package kernel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/tool"
	"relay/internal/trace"
)

var ErrBusy = errors.New("kernel is busy")

// EgressSink receives thread-safe egress events emitted by the kernel.
type EgressSink interface {
	Emit(event map[string]any)
}

type Kernel struct {
	Profile  *profile.EffectiveProfile
	Log      *trace.Log
	Tools    *tool.Manager
	Provider *provider.Client
	Egress   EgressSink

	mu            sync.Mutex
	running       bool
	runRequested  bool
	cancelCurrent context.CancelFunc
	workerDone    chan struct{}
	mailbox       []trace.Entry
}

func New(prof *profile.EffectiveProfile, log *trace.Log, tools *tool.Manager, prov *provider.Client, egress EgressSink) *Kernel {
	return &Kernel{Profile: prof, Log: log, Tools: tools, Provider: prov, Egress: egress}
}

func (k *Kernel) emit(event map[string]any) {
	if k.Egress != nil {
		k.Egress.Emit(event)
	}
}

func (k *Kernel) emitTrace(entries []trace.Entry) {
	for _, e := range entries {
		k.emit(map[string]any{"type": "trace", "entry": e})
	}
}

// Append enqueues an observation or compaction entry. Never returns ErrBusy.
func (k *Kernel) Append(entry trace.Entry) (bool, error) {
	if entry.Type != trace.TypeObservation && entry.Type != trace.TypeCompaction {
		return false, fmt.Errorf("append only accepts observation or compaction, got %q", entry.Type)
	}
	k.mu.Lock()
	if k.running {
		k.mailbox = append(k.mailbox, entry)
		k.mu.Unlock()
		return true, nil
	}
	committed, err := k.Log.Append(entry)
	k.mu.Unlock()
	if err != nil {
		return false, err
	}
	k.emitTrace(committed)
	return false, nil
}

// Run idempotently drives the Worker loop until a fixed point.
func (k *Kernel) Run() bool {
	k.mu.Lock()
	if k.running {
		k.runRequested = true
		k.mu.Unlock()
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	k.running, k.runRequested, k.cancelCurrent, k.workerDone = true, false, cancel, done
	k.mu.Unlock()
	go k.workerLoop(ctx, cancel, done)
	return false
}

// Abort cancels any in-flight LLM stream or tool execution.
func (k *Kernel) Abort() bool {
	k.mu.Lock()
	k.runRequested = false
	cancel := k.cancelCurrent
	k.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// Checkout moves active_leaf_id to targetID (nil for root). Rejected if running.
func (k *Kernel) Checkout(targetID *string) error {
	k.mu.Lock()
	if k.running {
		k.mu.Unlock()
		return ErrBusy
	}
	committed, err := k.Log.Append(trace.Entry{Type: trace.TypeLeaf, TargetID: targetID})
	k.mu.Unlock()
	if err != nil {
		return err
	}
	k.emitTrace(committed)
	return nil
}

// WaitIdle blocks until any active Worker turn completes.
func (k *Kernel) WaitIdle() {
	k.mu.Lock()
	done := k.workerDone
	k.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Close aborts any active turn, waits for idle, and terminates tool processes.
func (k *Kernel) Close() {
	k.Abort()
	k.WaitIdle()
	if k.Tools != nil {
		k.Tools.Close()
	}
	if k.Log != nil {
		_ = k.Log.Close()
	}
}

func (k *Kernel) workerLoop(ctx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer close(done)
	defer cancel()

	finish := func(status string, errMsg *string) {
		k.mu.Lock()
		remaining := k.mailbox
		k.mailbox = nil
		var committed []trace.Entry
		if len(remaining) > 0 {
			committed, _ = k.Log.Append(remaining...)
		}
		k.running, k.runRequested, k.cancelCurrent = false, false, nil
		leaf := k.Log.ActiveLeafID()
		k.mu.Unlock()

		k.emitTrace(committed)
		k.emit(map[string]any{"type": "turn_end", "status": status, "active_leaf_id": nullableID(leaf), "error": errMsg})
	}
	finishErr := func(err error) {
		msg := err.Error()
		finish("error", &msg)
	}

	for {
		// Barrier 1: drain Mailbox at Step start.
		k.mu.Lock()
		pending := k.mailbox
		k.mailbox = nil
		k.mu.Unlock()
		if len(pending) > 0 {
			committed, err := k.Log.Append(pending...)
			if err != nil {
				finishErr(err)
				return
			}
			k.emitTrace(committed)
		}
		if ctx.Err() != nil {
			finish("aborted", nil)
			return
		}

		// Pure deterministic projection & streaming inference.
		req := trace.Project(k.Profile, k.Log.ActivePath())
		partials := make(map[int]*partialBlock)
		res, err := k.Provider.Stream(ctx, req, func(d provider.Delta) {
			if d.BlockType == trace.BlockText || d.BlockType == trace.BlockThinking {
				pb := partials[d.BlockIndex]
				if pb == nil {
					pb = &partialBlock{blockType: d.BlockType}
					partials[d.BlockIndex] = pb
				}
				pb.buf.WriteString(d.Text)
			}
			ev := map[string]any{"type": "delta", "block_index": d.BlockIndex, "block_type": d.BlockType, "text": d.Text}
			if d.ToolUseID != "" {
				ev["tool_use_id"] = d.ToolUseID
			}
			if d.ToolName != "" {
				ev["tool_name"] = d.ToolName
			}
			k.emit(ev)
		})
		if err != nil {
			if ctx.Err() != nil {
				committed, appendErr := k.Log.Append(trace.Entry{
					Type: trace.TypeAction, Content: collectPartialBlocks(partials), StopReason: "aborted",
				})
				if appendErr == nil {
					k.emitTrace(committed)
				}
				finish("aborted", nil)
				return
			}
			k.emit(map[string]any{"type": "error", "code": "provider_error", "message": err.Error()})
			finishErr(err)
			return
		}

		committed, err := k.Log.Append(trace.Entry{
			Type: trace.TypeAction, Content: res.Content, StopReason: res.StopReason, ResponseID: res.ResponseID, Usage: res.Usage,
		})
		if err != nil {
			finishErr(err)
			return
		}
		k.emitTrace(committed)

		var toolUses []trace.Block
		for _, b := range res.Content {
			if b.Type == trace.BlockToolUse {
				toolUses = append(toolUses, b)
			}
		}
		if len(toolUses) > 0 {
			results := make([]trace.Block, 0, len(toolUses))
			aborted := false
			for i, tc := range toolUses {
				content, isErr, callErr := k.Tools.CallStream(ctx, tc.ID, tc.Name, tc.Input, func(chunk string) {
					k.emit(map[string]any{"type": "tool_delta", "tool_use_id": tc.ID, "name": tc.Name, "chunk": chunk})
				})
				if callErr != nil || ctx.Err() != nil {
					aborted = true
					for _, rem := range toolUses[i:] {
						results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: rem.ID, Content: "aborted", IsError: true})
					}
					break
				}
				results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: tc.ID, Content: content, IsError: isErr})
			}
			committedTool, err := k.Log.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: results})
			if err != nil {
				finishErr(err)
				return
			}
			k.emitTrace(committedTool)
			if aborted {
				finish("aborted", nil)
				return
			}
			continue
		}

		// Barrier 2: atomic fixed-point check before transitioning to Idle.
		k.mu.Lock()
		if len(k.mailbox) > 0 && k.runRequested {
			k.runRequested = false
			k.mu.Unlock()
			continue
		}
		remaining := k.mailbox
		k.mailbox = nil
		var trailing []trace.Entry
		if len(remaining) > 0 {
			trailing, _ = k.Log.Append(remaining...)
		}
		k.running, k.runRequested, k.cancelCurrent = false, false, nil
		leaf := k.Log.ActiveLeafID()
		k.mu.Unlock()

		k.emitTrace(trailing)
		k.emit(map[string]any{"type": "turn_end", "status": "completed", "active_leaf_id": nullableID(leaf), "error": nil})
		return
	}
}

type partialBlock struct {
	blockType string
	buf       strings.Builder
}

func collectPartialBlocks(partials map[int]*partialBlock) []trace.Block {
	if len(partials) == 0 {
		return nil
	}
	idxs := make([]int, 0, len(partials))
	for idx := range partials {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	blocks := make([]trace.Block, 0, len(idxs))
	for _, idx := range idxs {
		pb := partials[idx]
		if text := pb.buf.String(); text != "" {
			blocks = append(blocks, trace.Block{Type: pb.blockType, Text: text})
		}
	}
	return blocks
}

func nullableID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

// Package runtime implements the composable Layer 1 user-space Agent runtime:
// tool registry (built-in local tools + external resident-jsonl processes with LSP soft cancel),
// approval hooks, live tool_delta streaming, and the multi-step awaiting_tool loop.
// It treats Layer 0 (internal/kernel) strictly as a pure effect-yielding microkernel.
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"relay/internal/trace"
)

// Handler executes a single tool call in user-space.
type Handler func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (content string, isError bool, err error)

// ApprovalFunc optionally gates tool execution before running a side-effecting tool.
type ApprovalFunc func(ctx context.Context, call trace.Block) (allowed bool, denyReason string)

// Registry holds in-process handlers and external resident-jsonl tool processes.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	procs    []*residentProcess
}

func NewRegistry() *Registry {
	return &Registry{handlers: make(map[string]Handler)}
}

func (r *Registry) Register(name string, h Handler) {
	r.mu.Lock()
	r.handlers[name] = h
	r.mu.Unlock()
}

func (r *Registry) RegisterExternal(baseDir string, cfg ExternalToolConfig) {
	proc := &residentProcess{cfg: cfg, baseDir: baseDir}
	r.mu.Lock()
	r.procs = append(r.procs, proc)
	for _, toolName := range cfg.Tools {
		tn := toolName
		r.handlers[tn] = func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (string, bool, error) {
			return proc.call(ctx, callID, tn, input, onProgress)
		}
	}
	r.mu.Unlock()
}

// LoadExternalFile loads a JSON array of ExternalToolConfig entries from path.
func (r *Registry) LoadExternalFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfgs []ExternalToolConfig
	if err := json.Unmarshal(raw, &cfgs); err != nil {
		return fmt.Errorf("parse tools config %s: %w", path, err)
	}
	for _, cfg := range cfgs {
		r.RegisterExternal("", cfg)
	}
	return nil
}

// RegisterBuiltins registers the minimal ready-to-run local CLI toolset (bash, read_file, write_file).
func (r *Registry) RegisterBuiltins(defaultTimeout time.Duration) {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	r.Register("bash", func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (string, bool, error) {
		cmdStr, _ := input["cmd"].(string)
		if cmdStr == "" {
			return "missing cmd", true, nil
		}
		cctx, cancel := context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
		cmd := exec.CommandContext(cctx, "sh", "-c", cmdStr)
		setProcGroup(cmd)
		cmd.Cancel = func() error { killProcGroup(cmd); return nil }
		cmd.WaitDelay = 200 * time.Millisecond
		sw := &progressWriter{onProgress: onProgress}
		cmd.Stdout = sw
		cmd.Stderr = sw
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return "aborted", true, ctx.Err()
			}
			if cctx.Err() != nil {
				return fmt.Sprintf("bash timed out after %v\n%s", defaultTimeout, sw.String()), true, nil
			}
			return fmt.Sprintf("%s\nexit error: %v", sw.String(), err), true, nil
		}
		return sw.String(), false, nil
	})

	r.Register("read_file", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
		path, _ := input["path"].(string)
		b, err := os.ReadFile(path)
		if err != nil {
			return err.Error(), true, nil
		}
		return string(b), false, nil
	})

	r.Register("write_file", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
		path, _ := input["path"].(string)
		content, _ := input["content"].(string)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			return err.Error(), true, nil
		}
		return "ok", false, nil
	})
}

// Execute runs all pending tool_use blocks serially with optional approval gating and live progress.
// If ctx is cancelled mid-batch, remaining tool_use blocks receive synthetic aborted results.
func (r *Registry) Execute(ctx context.Context, toolUses []trace.Block, approve ApprovalFunc, onProgress func(callID, name, chunk string)) ([]trace.Block, bool) {
	results := make([]trace.Block, 0, len(toolUses))
	aborted := false
	for i, tc := range toolUses {
		if ctx.Err() != nil {
			aborted = true
			for _, rem := range toolUses[i:] {
				results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: rem.ID, Content: "aborted", IsError: true})
			}
			break
		}
		if approve != nil {
			allowed, reason := approve(ctx, tc)
			if ctx.Err() != nil {
				aborted = true
				for _, rem := range toolUses[i:] {
					results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: rem.ID, Content: "aborted", IsError: true})
				}
				break
			}
			if !allowed {
				if reason == "" {
					reason = "denied by user"
				}
				results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: tc.ID, Content: reason, IsError: true})
				continue
			}
		}
		r.mu.RLock()
		h, ok := r.handlers[tc.Name]
		r.mu.RUnlock()
		if !ok {
			results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: tc.ID, Content: fmt.Sprintf("unknown tool %q", tc.Name), IsError: true})
			continue
		}
		var cb func(string)
		if onProgress != nil {
			id, name := tc.ID, tc.Name
			cb = func(chunk string) { onProgress(id, name, chunk) }
		}
		content, isErr, callErr := h(ctx, tc.ID, tc.Input, cb)
		if callErr != nil || ctx.Err() != nil {
			aborted = true
			for _, rem := range toolUses[i:] {
				results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: rem.ID, Content: "aborted", IsError: true})
			}
			break
		}
		results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: tc.ID, Content: content, IsError: isErr})
	}
	return results, aborted
}

func (r *Registry) Close() {
	r.mu.Lock()
	procs := r.procs
	r.procs = nil
	r.mu.Unlock()
	for _, p := range procs {
		p.mu.Lock()
		p.cleanupLocked()
		p.mu.Unlock()
	}
}

type progressWriter struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	onProgress func(string)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	w.buf.Write(p)
	w.mu.Unlock()
	if w.onProgress != nil {
		w.onProgress(string(p))
	}
	return len(p), nil
}

func (w *progressWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

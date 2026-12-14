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
	"path/filepath"
	"strings"
	"sync"
	"time"

	"relay/internal/trace"
)

// Handler executes a single tool call in user-space.
type Handler func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (content string, isError bool, err error)

// ApprovalFunc optionally gates tool execution before running a side-effecting tool.
type ApprovalFunc func(ctx context.Context, call trace.Block) (allowed bool, denyReason string)

var xmlAttrReplacer = strings.NewReplacer(
	"&", "&amp;",
	`"`, "&quot;",
	"<", "&lt;",
	">", "&gt;",
)

// FormatControlEvent wraps Layer 1 runtime control-plane signals in a uniform XML envelope
// so models can cleanly distinguish runtime control events (permission denial, abort, timeout,
// unknown tool, transport failure) from raw command stdout/stderr or bare user input.
// Any embedded closing tag is escaped to prevent frame-boundary injection.
func FormatControlEvent(event, toolName, body string) string {
	safeEvent := xmlAttrReplacer.Replace(event)
	safeTool := xmlAttrReplacer.Replace(toolName)
	safeBody := strings.ReplaceAll(strings.TrimSpace(body), "</relay-runtime>", "&lt;/relay-runtime&gt;")
	if safeBody == "" {
		return fmt.Sprintf(`<relay-runtime event="%s" tool="%s" />`, safeEvent, safeTool)
	}
	return fmt.Sprintf(`<relay-runtime event="%s" tool="%s">%s</relay-runtime>`, safeEvent, safeTool, safeBody)
}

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

// RegisterBuiltins registers the minimal local toolset (bash, read_file, write_file) in the current working directory.
func (r *Registry) RegisterBuiltins(defaultTimeout time.Duration) {
	r.RegisterBuiltinsInDir(defaultTimeout, "")
}

// RegisterBuiltinsInDir registers the minimal local toolset rooted at workDir (if non-empty).
func (r *Registry) RegisterBuiltinsInDir(defaultTimeout time.Duration, workDir string) {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	resolvePath := func(p string) string {
		if workDir != "" && p != "" && !filepath.IsAbs(p) {
			return filepath.Join(workDir, p)
		}
		return p
	}
	r.Register("bash", func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (string, bool, error) {
		cmdStr, _ := input["cmd"].(string)
		if cmdStr == "" {
			return "missing cmd", true, nil
		}
		cctx, cancel := context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
		cmd := exec.CommandContext(cctx, "sh", "-c", cmdStr)
		if workDir != "" {
			cmd.Dir = workDir
		}
		setProcGroup(cmd)
		cmd.Cancel = func() error { killProcGroup(cmd); return nil }
		cmd.WaitDelay = 200 * time.Millisecond
		sw := &progressWriter{onProgress: onProgress}
		cmd.Stdout = sw
		cmd.Stderr = sw
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return FormatControlEvent("aborted", "bash", "Execution was interrupted before completion."), true, ctx.Err()
			}
			if cctx.Err() != nil {
				msg := fmt.Sprintf("Command timed out after %v.", defaultTimeout)
				if partial := strings.TrimSpace(sw.String()); partial != "" {
					msg += "\n" + partial
				}
				return FormatControlEvent("timeout", "bash", msg), true, nil
			}
			return fmt.Sprintf("%s\nexit error: %v", sw.String(), err), true, nil
		}
		return sw.String(), false, nil
	})

	r.Register("read_file", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
		path, _ := input["path"].(string)
		b, err := os.ReadFile(resolvePath(path))
		if err != nil {
			return err.Error(), true, nil
		}
		return string(b), false, nil
	})

	r.Register("write_file", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
		path, _ := input["path"].(string)
		content, _ := input["content"].(string)
		if err := os.WriteFile(resolvePath(path), []byte(content), 0644); err != nil {
			return err.Error(), true, nil
		}
		return "ok", false, nil
	})
}

// RegisterSkills registers the Layer 1 `read_skill` tool for progressive-disclosure SKILL.md loading.
// Directories are searched in order; skill names containing path separators or traversal are rejected.
func (r *Registry) RegisterSkills(dirs ...string) {
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if strings.TrimSpace(d) != "" {
			cleaned = append(cleaned, d)
		}
	}
	r.Register("read_skill", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
		name, _ := input["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return fmt.Sprintf("invalid skill name %q", name), true, nil
		}
		for _, dir := range cleaned {
			path := filepath.Join(dir, name, "SKILL.md")
			b, err := os.ReadFile(path)
			if err == nil {
				return string(b), false, nil
			}
		}
		return fmt.Sprintf("skill %q not found", name), true, nil
	})
}

// Execute runs all pending tool_use blocks serially with optional approval gating and live progress.
// If ctx is cancelled mid-batch, remaining tool_use blocks receive synthetic aborted control envelopes.
func (r *Registry) Execute(ctx context.Context, toolUses []trace.Block, approve ApprovalFunc, onProgress func(callID, name, chunk string)) ([]trace.Block, bool) {
	results := make([]trace.Block, 0, len(toolUses))
	aborted := false
	appendAborted := func(rem []trace.Block) {
		for _, tc := range rem {
			results = append(results, trace.Block{
				Type:      trace.BlockToolResult,
				ToolUseID: tc.ID,
				Content:   FormatControlEvent("aborted", tc.Name, "Execution was interrupted before completion."),
				IsError:   true,
			})
		}
	}
	for i, tc := range toolUses {
		if ctx.Err() != nil {
			aborted = true
			appendAborted(toolUses[i:])
			break
		}
		if approve != nil {
			allowed, reason := approve(ctx, tc)
			if ctx.Err() != nil {
				aborted = true
				appendAborted(toolUses[i:])
				break
			}
			if !allowed {
				body := "Tool call rejected by user."
				if strings.TrimSpace(reason) != "" {
					body = fmt.Sprintf("Tool call rejected by user. Reason: %s", strings.TrimSpace(reason))
				}
				results = append(results, trace.Block{
					Type:      trace.BlockToolResult,
					ToolUseID: tc.ID,
					Content:   FormatControlEvent("permission_denied", tc.Name, body),
					IsError:   true,
				})
				continue
			}
		}
		r.mu.RLock()
		h, ok := r.handlers[tc.Name]
		r.mu.RUnlock()
		if !ok {
			results = append(results, trace.Block{
				Type:      trace.BlockToolResult,
				ToolUseID: tc.ID,
				Content:   FormatControlEvent("unknown_tool", tc.Name, fmt.Sprintf("No handler registered for tool %q.", tc.Name)),
				IsError:   true,
			})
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
			appendAborted(toolUses[i:])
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

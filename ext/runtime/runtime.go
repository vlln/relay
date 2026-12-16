// Package runtime implements the composable Layer 1 user-space Agent runtime:
// tool registry (built-in local tools + external resident-jsonl processes with LSP soft cancel),
// approval hooks, live tool_delta streaming, and the multi-step awaiting_tool loop.
// It treats Layer 0 (internal/kernel) strictly as a pure effect-yielding microkernel.
package runtime

import (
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
	safeBody := strings.ReplaceAll(strings.TrimSpace(body), "</runtime>", "&lt;/runtime&gt;")
	if safeBody == "" {
		return fmt.Sprintf(`<runtime event="%s" tool="%s" />`, safeEvent, safeTool)
	}
	return fmt.Sprintf(`<runtime event="%s" tool="%s">%s</runtime>`, safeEvent, safeTool, safeBody)
}

// Registry holds in-process handlers and external resident-jsonl tool processes.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	procs    []*residentProcess
}

func NewRegistry() *Registry {
	return &Registry{
		handlers: make(map[string]Handler),
	}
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

// RegisterDefaults registers all standard Layer 1 extension tools (shell, fs, pty, subagent, skills).
func (r *Registry) RegisterDefaults(defaultTimeout time.Duration, profileDir, workDir, relayBin string) {
	r.RegisterDefaultShell(defaultTimeout, workDir)
	r.RegisterDefaultFS(defaultTimeout, workDir)
	r.RegisterDefaultPTY(defaultTimeout)
	r.RegisterDefaultWeb(defaultTimeout)
	r.RegisterDefaultSubagent(defaultTimeout, profileDir, workDir, relayBin)
	if strings.TrimSpace(profileDir) != "" {
		r.RegisterSkills(filepath.Join(profileDir, "skills"))
	}
}

// RegisterDefaultShell locates ext/relay-tool-shell (via RELAY_TOOL_SHELL, sibling binary,
// ./bin/relay-tool-shell, or PATH) and registers it as the external `bash` tool.
func (r *Registry) RegisterDefaultShell(defaultTimeout time.Duration, workDir string) {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	bin := FindExtBinary("RELAY_TOOL_SHELL", "relay-tool-shell")
	if bin == "" {
		return
	}
	var args []string
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	args = append(args, "--timeout-ms", fmt.Sprintf("%d", defaultTimeout.Milliseconds()))
	r.RegisterExternal("", ExternalToolConfig{
		Name:      "shell",
		Command:   bin,
		Args:      args,
		TimeoutMs: int(defaultTimeout.Milliseconds()) + 5000,
		Tools:     []string{"bash"},
	})
}


// RegisterDefaultFS locates ext/relay-tool-fs (via RELAY_TOOL_FS, sibling binary,
// ./bin/relay-tool-fs, or PATH) and registers read_file, write_file, edit_file, glob, grep.
func (r *Registry) RegisterDefaultFS(defaultTimeout time.Duration, workDir string) {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	bin := FindExtBinary("RELAY_TOOL_FS", "relay-tool-fs")
	if bin == "" {
		return
	}
	var args []string
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	r.RegisterExternal("", ExternalToolConfig{
		Name:      "fs",
		Command:   bin,
		Args:      args,
		TimeoutMs: int(defaultTimeout.Milliseconds()) + 5000,
		Tools:     []string{"read_file", "write_file", "edit_file", "glob", "grep"},
	})
}

// RegisterDefaultPTY locates ext/relay-tool-pty (via RELAY_TOOL_PTY, sibling binary,
// ./bin/relay-tool-pty, or PATH) and registers it as the external `pty_*` tools.
func (r *Registry) RegisterDefaultPTY(defaultTimeout time.Duration) {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	bin := FindExtBinary("RELAY_TOOL_PTY", "relay-tool-pty")
	if bin == "" {
		return
	}
	r.RegisterExternal("", ExternalToolConfig{
		Name:      "pty",
		Command:   bin,
		TimeoutMs: int(defaultTimeout.Milliseconds()) + 5000,
		Tools:     []string{"pty_open", "pty_send", "pty_read", "pty_close"},
	})
}

// RegisterDefaultWeb locates ext/relay-tool-web and registers the `web_fetch` tool.
func (r *Registry) RegisterDefaultWeb(defaultTimeout time.Duration) {
	if defaultTimeout <= 0 {
		defaultTimeout = 20 * time.Second
	}
	bin := FindExtBinary("RELAY_TOOL_WEB", "relay-tool-web")
	if bin == "" {
		return
	}
	r.RegisterExternal("", ExternalToolConfig{
		Name:      "web",
		Command:   bin,
		Args:      []string{"--timeout-ms", fmt.Sprintf("%d", defaultTimeout.Milliseconds())},
		TimeoutMs: int(defaultTimeout.Milliseconds()) + 5000,
		Tools:     []string{"web_fetch"},
	})
}

// RegisterDefaultSubagent locates ext/relay-tool-subagent and registers the `subagent` tool.
func (r *Registry) RegisterDefaultSubagent(defaultTimeout time.Duration, profileDir, workDir, relayBin string) {
	if defaultTimeout <= 0 {
		defaultTimeout = 120 * time.Second
	}
	bin := FindExtBinary("RELAY_TOOL_SUBAGENT", "relay-tool-subagent")
	if bin == "" || strings.TrimSpace(profileDir) == "" {
		return
	}
	args := []string{"--profile", profileDir, "--timeout-ms", fmt.Sprintf("%d", defaultTimeout.Milliseconds())}
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	if relayBin != "" {
		args = append(args, "--relay", relayBin)
	}
	r.RegisterExternal("", ExternalToolConfig{
		Name:      "subagent",
		Command:   bin,
		Args:      args,
		TimeoutMs: int(defaultTimeout.Milliseconds()) + 5000,
		Tools:     []string{"subagent"},
	})
}

func FindExtBinary(envKey, name string) string {
	if bin := os.Getenv(envKey); bin != "" {
		return bin
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if _, err := os.Stat(filepath.Join("bin", name)); err == nil {
		return filepath.Join("bin", name)
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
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

// Execute runs all pending tool_use blocks (concurrently when len > 1 and approve == nil,
// serially when approve != nil) with optional approval gating and live progress.
// If ctx is cancelled mid-batch, remaining tool_use blocks receive synthetic aborted control envelopes.
func (r *Registry) Execute(ctx context.Context, toolUses []trace.Block, approve ApprovalFunc, onProgress func(callID, name, chunk string)) ([]trace.Block, bool) {
	if approve == nil && len(toolUses) > 1 {
		results := make([]trace.Block, len(toolUses))
		var progMu sync.Mutex
		var abortMu sync.Mutex
		aborted := false
		var wg sync.WaitGroup
		for i, tc := range toolUses {
			wg.Add(1)
			go func(idx int, call trace.Block) {
				defer wg.Done()
				if ctx.Err() != nil {
					abortMu.Lock()
					aborted = true
					abortMu.Unlock()
					results[idx] = trace.Block{
						Type:      trace.BlockToolResult,
						ToolUseID: call.ID,
						Content:   FormatControlEvent("aborted", call.Name, "Execution was interrupted before completion."),
						IsError:   true,
					}
					return
				}
				r.mu.RLock()
				h, ok := r.handlers[call.Name]
				r.mu.RUnlock()
				if !ok {
					results[idx] = trace.Block{
						Type:      trace.BlockToolResult,
						ToolUseID: call.ID,
						Content:   FormatControlEvent("unknown_tool", call.Name, fmt.Sprintf("No handler registered for tool %q.", call.Name)),
						IsError:   true,
					}
					return
				}
				var cb func(string)
				if onProgress != nil {
					cb = func(chunk string) {
						progMu.Lock()
						onProgress(call.ID, call.Name, chunk)
						progMu.Unlock()
					}
				}
				content, isErr, callErr := h(ctx, call.ID, call.Input, cb)
				if callErr != nil || ctx.Err() != nil {
					abortMu.Lock()
					aborted = true
					abortMu.Unlock()
					results[idx] = trace.Block{
						Type:      trace.BlockToolResult,
						ToolUseID: call.ID,
						Content:   FormatControlEvent("aborted", call.Name, "Execution was interrupted before completion."),
						IsError:   true,
					}
					return
				}
				results[idx] = trace.Block{Type: trace.BlockToolResult, ToolUseID: call.ID, Content: content, IsError: isErr}
			}(i, tc)
		}
		wg.Wait()
		return results, aborted
	}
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


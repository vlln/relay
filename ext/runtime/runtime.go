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

	"relay/ext/toolhost"
	"relay/ext/toolschema"
	"relay/internal/trace"
)

// Handler executes a single tool call in user-space.
type Handler func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (content string, isError bool, err error)

// ApprovalFunc optionally gates tool execution before running a side-effecting tool.
type ApprovalFunc func(ctx context.Context, call trace.Block) (allowed bool, denyReason string)

// FormatControlEvent wraps Layer 1 runtime control-plane signals in a uniform XML envelope.
func FormatControlEvent(event, toolName, body string) string {
	return toolhost.FormatControlEventAttrs(event, toolName, nil, body)
}

// Registry holds in-process handlers and external resident-jsonl tool processes.
type Registry struct {
	mu           sync.RWMutex
	handlers     map[string]Handler
	procs        []*residentProcess
	daemonSocket string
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

func (r *Registry) Handler(name string) Handler {
	r.mu.RLock()
	h := r.handlers[name]
	r.mu.RUnlock()
	return h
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

func profileUsesPiToolset(profileDir string) bool {
	if strings.TrimSpace(profileDir) == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(profileDir, "manifest.json"))
	if err != nil {
		return false
	}
	var m struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	for _, t := range m.Tools {
		if t.Name == "read" || t.Name == "edit" || t.Name == "write" {
			return true
		}
	}
	return false
}

// RegisterDefaults registers all standard Layer 1 extension tools (shell, fs, pty, subagent, skills),
// or relay-tool-pi when the profile declares the minimalist pi toolset (read, bash, edit, write).

// SetDaemonSocket configures an optional relay serve Unix socket path forwarded
// to child subagent processes so they share the daemon's HTTP/2 connection pool.
func (r *Registry) SetDaemonSocket(sock string) {
	r.mu.Lock()
	r.daemonSocket = strings.TrimSpace(sock)
	r.mu.Unlock()
}

func (r *Registry) RegisterDefaults(defaultTimeout time.Duration, profileDir, workDir, relayBin string) {
	if profileUsesPiToolset(profileDir) {
		r.RegisterDefaultPi(defaultTimeout, workDir)
	} else {
		r.RegisterDefaultShell(defaultTimeout, workDir)
		r.RegisterDefaultFS(defaultTimeout, workDir)
	}
	r.RegisterDefaultPTY(defaultTimeout)
	r.RegisterDefaultWeb(defaultTimeout)
	r.RegisterDefaultSubagent(defaultTimeout, profileDir, workDir, relayBin)

}

func (r *Registry) RegisterDefaultPi(defaultTimeout time.Duration, workDir string) {
	var args []string
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	r.registerToolBinary("pi", "RELAY_TOOL_PI", "relay-tool-pi", defaultTimeout, 60*time.Second, args...)
}

func (r *Registry) registerToolBinary(setName, envKey, binName string, defaultTimeout, fallback time.Duration, args ...string) {
	if defaultTimeout <= 0 {
		defaultTimeout = fallback
	}
	var bin string
	var cmdArgs []string
	if override := strings.TrimSpace(os.Getenv(envKey)); override != "" {
		bin = override
		cmdArgs = append(cmdArgs, args...)
	} else if selfBin, prefix, ok := SelfExtCommand(binName); ok {
		bin = selfBin
		cmdArgs = append(cmdArgs, prefix...)
		cmdArgs = append(cmdArgs, args...)
	} else if p := FindExtBinary("", binName); p != "" {
		// -tags no_ext builds have no bundled applets and use PATH tools.
		bin = p
		cmdArgs = append(cmdArgs, args...)
	} else {
		return
	}
	decls, err := toolschema.Set(setName)
	if err != nil {
		return
	}
	tools := make([]string, len(decls))
	for i, d := range decls {
		tools[i] = d.Name
	}
	r.RegisterExternal("", ExternalToolConfig{
		Name:      setName,
		Command:   bin,
		Args:      cmdArgs,
		TimeoutMs: int(defaultTimeout.Milliseconds()) + 5000,
		Stateless: setName == "pi" || setName == "fs" || setName == "web" || setName == "subagent",
		Tools:     tools,
	})
}

func (r *Registry) RegisterDefaultShell(defaultTimeout time.Duration, workDir string) {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	var args []string
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	args = append(args, "--timeout-ms", fmt.Sprintf("%d", defaultTimeout.Milliseconds()))
	r.registerToolBinary("shell", "RELAY_TOOL_SHELL", "relay-tool-shell", defaultTimeout, 60*time.Second, args...)
}

func (r *Registry) RegisterDefaultFS(defaultTimeout time.Duration, workDir string) {
	var args []string
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	r.registerToolBinary("fs", "RELAY_TOOL_FS", "relay-tool-fs", defaultTimeout, 60*time.Second, args...)
}

func (r *Registry) RegisterDefaultPTY(defaultTimeout time.Duration) {
	r.registerToolBinary("pty", "RELAY_TOOL_PTY", "relay-tool-pty", defaultTimeout, 60*time.Second)
}

func (r *Registry) RegisterDefaultWeb(defaultTimeout time.Duration) {
	if defaultTimeout <= 0 {
		defaultTimeout = 20 * time.Second
	}
	r.registerToolBinary("web", "RELAY_TOOL_WEB", "relay-tool-web", defaultTimeout, 20*time.Second,
		"--timeout-ms", fmt.Sprintf("%d", defaultTimeout.Milliseconds()))
}

func (r *Registry) RegisterDefaultSubagent(defaultTimeout time.Duration, profileDir, workDir, relayBin string) {
	if strings.TrimSpace(profileDir) == "" {
		return
	}
	if defaultTimeout <= 0 {
		defaultTimeout = 120 * time.Second
	}
	args := []string{"--profile", profileDir, "--timeout-ms", fmt.Sprintf("%d", defaultTimeout.Milliseconds())}
	if workDir != "" {
		args = append(args, "--work-dir", workDir)
	}
	if relayBin != "" {
		args = append(args, "--relay", relayBin)
	}
	r.mu.RLock()
	dsock := r.daemonSocket
	r.mu.RUnlock()
	if dsock != "" {
		args = append(args, "--daemon", dsock)
	}
	r.registerToolBinary("subagent", "RELAY_TOOL_SUBAGENT", "relay-tool-subagent", defaultTimeout, 120*time.Second, args...)
}

// SelfExtCommand returns the current executable plus the `_ext <applet>` argument
// prefix when this process is a full relay multicall binary (!no_ext builds, excluding
// Go .test binaries and standalone relay-tool-*/relay-acp wrappers). It does not
// depend on a specific executable name (renamed binaries work), install directory,
// working directory, or PATH.
func SelfExtCommand(binName string) (string, []string, bool) {
	if !embeddedApplets {
		return "", nil, false
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return "", nil, false
	}
	base := strings.TrimSuffix(filepath.Base(exe), ".exe")
	// Go test binaries and standalone applet wrappers do not host the multicall
	// dispatcher under arbitrary subcommands; only full relay CLI executables do.
	if strings.HasSuffix(base, ".test") || base == "relay-acp" || base == "relay-compact" ||
		base == "relay-mcp" || strings.HasPrefix(base, "relay-tool-") {
		return "", nil, false
	}
	return exe, []string{"_ext", binName}, true
}

// FindExtBinary resolves an external tool binary for explicit overrides and
// -tags no_ext builds: it checks envKey first and otherwise searches PATH only.
// It deliberately never searches CWD-relative ./bin directories (which would let
// an untrusted repo's ./bin hijack built-in tool execution).
func FindExtBinary(envKey, name string) string {
	if bin := strings.TrimSpace(os.Getenv(envKey)); bin != "" {
		return bin
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// Execute runs all pending tool_use blocks (concurrently when len > 1 and approve == nil,
// serially when approve != nil) with optional approval gating and live progress.
// If ctx is cancelled mid-batch, remaining tool_use blocks receive synthetic aborted control envelopes.
func controlResult(call trace.Block, event, body string) trace.Block {
	return trace.Block{Type: trace.BlockToolResult, ToolUseID: call.ID, Content: FormatControlEvent(event, call.Name, body), IsError: true}
}

func abortedResult(call trace.Block) trace.Block {
	return controlResult(call, "aborted", "Execution was interrupted before completion.")
}

func (r *Registry) execOne(ctx context.Context, call trace.Block, cb func(string)) (trace.Block, bool) {
	if ctx.Err() != nil {
		return abortedResult(call), true
	}
	r.mu.RLock()
	h, ok := r.handlers[call.Name]
	r.mu.RUnlock()
	if !ok {
		return controlResult(call, "unknown_tool", fmt.Sprintf("No handler registered for tool %q.", call.Name)), false
	}
	content, isErr, callErr := h(ctx, call.ID, call.Input, cb)
	if callErr != nil || ctx.Err() != nil {
		return abortedResult(call), true
	}
	return trace.Block{Type: trace.BlockToolResult, ToolUseID: call.ID, Content: content, IsError: isErr}, false
}

func (r *Registry) Execute(ctx context.Context, toolUses []trace.Block, approve ApprovalFunc, onProgress func(callID, name, chunk string)) ([]trace.Block, bool) {
	if approve == nil && len(toolUses) > 1 {
		results := make([]trace.Block, len(toolUses))
		var progMu, abortMu sync.Mutex
		aborted := false
		var wg sync.WaitGroup
		for i, tc := range toolUses {
			wg.Add(1)
			go func(idx int, call trace.Block) {
				defer wg.Done()
				var cb func(string)
				if onProgress != nil {
					cb = func(chunk string) {
						progMu.Lock()
						onProgress(call.ID, call.Name, chunk)
						progMu.Unlock()
					}
				}
				res, ab := r.execOne(ctx, call, cb)
				results[idx] = res
				if ab {
					abortMu.Lock()
					aborted = true
					abortMu.Unlock()
				}
			}(i, tc)
		}
		wg.Wait()
		return results, aborted
	}
	results := make([]trace.Block, 0, len(toolUses))
	aborted := false
	appendAborted := func(rem []trace.Block) {
		for _, tc := range rem {
			results = append(results, abortedResult(tc))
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
				results = append(results, controlResult(tc, "permission_denied", body))
				continue
			}
		}
		var cb func(string)
		if onProgress != nil {
			id, name := tc.ID, tc.Name
			cb = func(chunk string) { onProgress(id, name, chunk) }
		}
		res, ab := r.execOne(ctx, tc, cb)
		if ab {
			aborted = true
			appendAborted(toolUses[i:])
			break
		}
		results = append(results, res)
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

// HasLiveStatefulProcesses reports whether any non-stateless resident tool
// process (such as pty, shell, MCP servers, or custom external tools) is
// currently running inside this registry.
func (r *Registry) HasLiveStatefulProcesses() bool {
	r.mu.RLock()
	procs := append([]*residentProcess(nil), r.procs...)
	r.mu.RUnlock()
	for _, p := range procs {
		if !p.cfg.Stateless && p.isRunning() {
			return true
		}
	}
	return false
}

// CloseStateless stops only stateless resident tool processes (e.g. pi, fs, web,
// subagent), preserving any running stateful processes such as pty, shell, or MCP.
func (r *Registry) CloseStateless() {
	r.mu.RLock()
	procs := append([]*residentProcess(nil), r.procs...)
	r.mu.RUnlock()
	for _, p := range procs {
		if p.cfg.Stateless {
			p.mu.Lock()
			p.cleanupLocked()
			p.mu.Unlock()
		}
	}
}

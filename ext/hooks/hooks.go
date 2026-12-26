// Package hooks implements lightweight, zero-dependency Layer 2 shell hooks
// configured via ~/.relay/config.json or <workDir>/.relay/config.json.
// Hooks receive JSON event payloads on stdin; pre_tool_use hooks block tool
// execution when they exit non-zero.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"relay/ext/procutil"
)

const DefaultTimeout = 5 * time.Second

// Hook defines a single shell command hook for a lifecycle event.
type Hook struct {
	Command   string `json:"command"`
	Matcher   string `json:"matcher,omitempty"`    // optional regex matched against tool_name
	TimeoutMs int    `json:"timeout_ms,omitempty"` // defaults to 5000ms
}

// Config groups hooks by lifecycle event name.
type Config struct {
	PreToolUse  []Hook `json:"pre_tool_use,omitempty"`
	PostToolUse []Hook `json:"post_tool_use,omitempty"`
	TurnEnd     []Hook `json:"turn_end,omitempty"`
}

// Runner executes configured lifecycle hooks.
type Runner struct {
	cfg Config
}

// Event is the JSON payload piped to a hook's stdin.
type Event struct {
	Event        string         `json:"event"`
	SessionDir   string         `json:"session_dir,omitempty"`
	Cwd          string         `json:"cwd,omitempty"`
	ToolName     string         `json:"tool_name,omitempty"`
	ToolInput    map[string]any `json:"tool_input,omitempty"`
	IsError      bool           `json:"is_error,omitempty"`
	Output       string         `json:"output,omitempty"`
	Status       string         `json:"status,omitempty"`
	ActiveLeafID string         `json:"active_leaf_id,omitempty"`
}

// NewRunner constructs a Runner from an explicit Config.
func NewRunner(cfg Config) *Runner {
	return &Runner{cfg: cfg}
}

// Load reads optional hooks from global RelayHome/config.json and project workDir/.relay/config.json.
// Missing files are ignored; malformed JSON returns an explicit error.
func Load(relayHome, workDir string) (*Runner, error) {
	var merged Config
	var paths []string
	if strings.TrimSpace(relayHome) != "" {
		paths = append(paths, filepath.Join(relayHome, "config.json"))
	}
	if strings.TrimSpace(workDir) != "" {
		paths = append(paths, filepath.Join(workDir, ".relay", "config.json"))
	}
	seen := make(map[string]bool)
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		raw, err := os.ReadFile(abs)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("read hooks config %s: %w", abs, err)
		}
		var doc struct {
			Hooks *Config `json:"hooks"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("parse hooks config %s: %w", abs, err)
		}
		if doc.Hooks != nil {
			merged.PreToolUse = append(merged.PreToolUse, doc.Hooks.PreToolUse...)
			merged.PostToolUse = append(merged.PostToolUse, doc.Hooks.PostToolUse...)
			merged.TurnEnd = append(merged.TurnEnd, doc.Hooks.TurnEnd...)
		}
	}
	return &Runner{cfg: merged}, nil
}

// HasPreToolUse reports whether any pre_tool_use hook is configured.
func (r *Runner) HasPreToolUse() bool {
	return r != nil && len(r.cfg.PreToolUse) > 0
}

// RunPreToolUse runs all matching pre_tool_use hooks in order.
// Returns (true, "") to allow, or (false, reason) if any hook exits non-zero.
func (r *Runner) RunPreToolUse(ctx context.Context, ev Event) (bool, string) {
	if r == nil || len(r.cfg.PreToolUse) == 0 {
		return true, ""
	}
	ev.Event = "pre_tool_use"
	for _, h := range r.cfg.PreToolUse {
		if !matchesTool(h.Matcher, ev.ToolName) {
			continue
		}
		out, err := execHook(ctx, h, ev)
		if err != nil {
			reason := strings.TrimSpace(out)
			if reason == "" {
				reason = err.Error()
			}
			return false, fmt.Sprintf("blocked by pre_tool_use hook: %s", reason)
		}
	}
	return true, ""
}

// RunPostToolUse runs all matching post_tool_use hooks and returns any warning messages.
func (r *Runner) RunPostToolUse(ctx context.Context, ev Event) []string {
	if r == nil || len(r.cfg.PostToolUse) == 0 {
		return nil
	}
	ev.Event = "post_tool_use"
	var warns []string
	for _, h := range r.cfg.PostToolUse {
		if !matchesTool(h.Matcher, ev.ToolName) {
			continue
		}
		if out, err := execHook(ctx, h, ev); err != nil {
			msg := strings.TrimSpace(out)
			if msg == "" {
				msg = err.Error()
			}
			warns = append(warns, fmt.Sprintf("post_tool_use hook (%s): %s", h.Command, msg))
		}
	}
	return warns
}

// RunTurnEnd runs all turn_end hooks and returns any warning messages.
func (r *Runner) RunTurnEnd(ctx context.Context, ev Event) []string {
	if r == nil || len(r.cfg.TurnEnd) == 0 {
		return nil
	}
	ev.Event = "turn_end"
	var warns []string
	for _, h := range r.cfg.TurnEnd {
		if out, err := execHook(ctx, h, ev); err != nil {
			msg := strings.TrimSpace(out)
			if msg == "" {
				msg = err.Error()
			}
			warns = append(warns, fmt.Sprintf("turn_end hook (%s): %s", h.Command, msg))
		}
	}
	return warns
}

func matchesTool(matcher, toolName string) bool {
	m := strings.TrimSpace(matcher)
	if m == "" || m == "*" {
		return true
	}
	re, err := regexp.Compile("^(?:" + m + ")$")
	if err != nil {
		return m == toolName
	}
	return re.MatchString(toolName)
}

func execHook(ctx context.Context, h Hook, ev Event) (string, error) {
	if strings.TrimSpace(h.Command) == "" {
		return "", nil
	}
	timeout := DefaultTimeout
	if h.TimeoutMs > 0 {
		timeout = time.Duration(h.TimeoutMs) * time.Millisecond
	}
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/C", h.Command)
	} else {
		cmd = exec.Command("sh", "-c", h.Command)
	}
	procutil.SetGroup(cmd)
	if strings.TrimSpace(ev.Cwd) != "" {
		cmd.Dir = ev.Cwd
	}
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			if s := strings.TrimSpace(stderr.String()); s != "" {
				return s, err
			}
			return strings.TrimSpace(stdout.String()), err
		}
		return strings.TrimSpace(stdout.String()), nil
	case <-hctx.Done():
		procutil.KillGroup(cmd)
		<-done
		return "hook timed out", hctx.Err()
	}
}

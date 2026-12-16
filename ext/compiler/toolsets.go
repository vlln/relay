package compiler

import (
	"fmt"
	"strings"

	"relay/internal/profile"
)

func builtinToolSet(name string) ([]profile.ToolDeclaration, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "fs":
		return []profile.ToolDeclaration{
			{
				Name:        "read_file",
				Description: "Read a UTF-8 text file with 1-indexed line numbers. Supports offset (1-based line) and limit (max lines).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":   map[string]any{"type": "string", "description": "File path (relative to work_dir or absolute)"},
						"offset": map[string]any{"type": "integer", "description": "1-indexed start line (default 1)"},
						"limit":  map[string]any{"type": "integer", "description": "Max lines to return (default 200, max 2000)"},
					},
					"required": []string{"path"},
				},
			},
			{
				Name:        "write_file",
				Description: "Atomically create or overwrite a file with exact UTF-8 content, creating parent directories if needed.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":    map[string]any{"type": "string", "description": "File path"},
						"content": map[string]any{"type": "string", "description": "Complete file content"},
					},
					"required": []string{"path", "content"},
				},
			},
			{
				Name:        "edit_file",
				Description: "Replace exact text in a file. Fails unless old_string matches uniquely (or replace_all is true).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":        map[string]any{"type": "string", "description": "File path"},
						"old_string":  map[string]any{"type": "string", "description": "Exact substring to replace"},
						"new_string":  map[string]any{"type": "string", "description": "Replacement substring"},
						"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring uniqueness"},
					},
					"required": []string{"path", "old_string", "new_string"},
				},
			},
			{
				Name:        "glob",
				Description: "Find files matching a glob pattern (supports ** for recursive directory matching), ignoring .git and node_modules.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern": map[string]any{"type": "string", "description": "Glob pattern (e.g. **/*.go, src/*.ts)"},
						"path":    map[string]any{"type": "string", "description": "Optional base directory (default work_dir)"},
					},
					"required": []string{"pattern"},
				},
			},
			{
				Name:        "grep",
				Description: "Search file contents using a regular expression, returning path:line:text matches.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern":          map[string]any{"type": "string", "description": "Regular expression pattern"},
						"path":             map[string]any{"type": "string", "description": "Optional file or directory to search (default work_dir)"},
						"glob":             map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. *.go)"},
						"case_insensitive": map[string]any{"type": "boolean", "description": "Case-insensitive regex matching"},
						"max_results":      map[string]any{"type": "integer", "description": "Max matching lines (default 100, max 500)"},
					},
					"required": []string{"pattern"},
				},
			},
		}, nil
	case "shell":
		return []profile.ToolDeclaration{
			{
				Name:        "bash",
				Description: "Execute a shell command in the workspace, with optional background job management (action=run|poll|wait|kill).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command":         map[string]any{"type": "string", "description": "Shell command to run (required for action=run)"},
						"action":          map[string]any{"type": "string", "description": "run (default), poll, wait, or kill"},
						"job_id":          map[string]any{"type": "string", "description": "Background job ID for poll/wait/kill"},
						"timeout_ms":      map[string]any{"type": "integer", "description": "Command timeout in milliseconds"},
						"soft_timeout_ms": map[string]any{"type": "integer", "description": "Auto-background after soft_timeout_ms and return job_id"},
						"run_in_background": map[string]any{"type": "boolean", "description": "Start command in background immediately and return job_id"},
					},
				},
			},
		}, nil
	case "pty":
		return []profile.ToolDeclaration{
			{
				Name:        "pty_open",
				Description: "Open an interactive PTY session for REPLs or TUIs.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{"type": "string", "description": "Executable or shell command"},
						"args":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"cols":    map[string]any{"type": "integer"},
						"rows":    map[string]any{"type": "integer"},
					},
					"required": []string{"command"},
				},
			},
			{
				Name:        "pty_send",
				Description: "Write input bytes/text to an open PTY session.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"session_id": map[string]any{"type": "string"},
						"data":       map[string]any{"type": "string"},
					},
					"required": []string{"session_id", "data"},
				},
			},
			{
				Name:        "pty_read",
				Description: "Read buffered ANSI-stripped output from a PTY session.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"session_id": map[string]any{"type": "string"},
						"wait_ms":    map[string]any{"type": "integer"},
					},
					"required": []string{"session_id"},
				},
			},
			{
				Name:        "pty_close",
				Description: "Close a PTY session and terminate its child process.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"session_id": map[string]any{"type": "string"},
					},
					"required": []string{"session_id"},
				},
			},
		}, nil
	case "subagent":
		return []profile.ToolDeclaration{
			{
				Name:        "subagent",
				Description: "Delegate a focused sub-task to an isolated child agent session with its own fresh context window.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"prompt":   map[string]any{"type": "string", "description": "Self-contained task prompt for the subagent"},
						"profile":  map[string]any{"type": "string", "description": "Optional frozen EffectiveProfile directory"},
						"work_dir": map[string]any{"type": "string", "description": "Optional working directory"},
					},
					"required": []string{"prompt"},
				},
			},
		}, nil
	default:
		return nil, fmt.Errorf("unknown tool_set %q (supported: fs, shell, pty, subagent)", name)
	}
}

func appendUniqueTools(dst, add []profile.ToolDeclaration) []profile.ToolDeclaration {
	seen := make(map[string]bool, len(dst))
	for _, t := range dst {
		seen[t.Name] = true
	}
	for _, t := range add {
		if !seen[t.Name] {
			seen[t.Name] = true
			dst = append(dst, t)
		}
	}
	return dst
}

// Package toolschema is the single source of truth for built-in Layer 1 tool declarations
// shared by ext/compiler (`tool_sets`) and ext/relay-tool-* (`--list-tools`).
// It intentionally imports zero internal relay packages.
package toolschema

import (
	"fmt"
	"strings"
)

type Declaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

func Set(name string) ([]Declaration, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "fs":
		return FS(), nil
	case "shell":
		return Shell(), nil
	case "pty":
		return PTY(), nil
	case "subagent":
		return Subagent(), nil
	case "web":
		return Web(), nil
	default:
		return nil, fmt.Errorf("unknown tool_set %q (supported: fs, shell, pty, subagent, web)", name)
	}
}

func FS() []Declaration {
	return []Declaration{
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
	}
}

func Shell() []Declaration {
	return []Declaration{
		{
			Name:        "bash",
			Description: "Execute a shell command in the workspace, with optional background job management (action=run|poll|wait|kill).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":           map[string]any{"type": "string", "description": "Shell command to run (required for action=run)"},
					"action":            map[string]any{"type": "string", "description": "run (default), poll, wait, or kill"},
					"job_id":            map[string]any{"type": "string", "description": "Background job ID for poll/wait/kill"},
					"timeout_ms":        map[string]any{"type": "integer", "description": "Command timeout in milliseconds"},
					"soft_timeout_ms":   map[string]any{"type": "integer", "description": "Auto-background after soft_timeout_ms and return job_id"},
					"run_in_background": map[string]any{"type": "boolean", "description": "Start command in background immediately and return job_id"},
				},
			},
		},
	}
}

func PTY() []Declaration {
	return []Declaration{
		{
			Name:        "pty_open",
			Description: "Open an interactive PTY session for REPLs, debuggers, or TUIs.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":     map[string]any{"type": "string", "description": "Executable or shell command"},
					"args":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"cwd":         map[string]any{"type": "string", "description": "Working directory"},
					"env":         map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
					"cols":        map[string]any{"type": "integer"},
					"rows":        map[string]any{"type": "integer"},
					"idle_ms":     map[string]any{"type": "integer"},
					"max_wait_ms": map[string]any{"type": "integer"},
					"expect":      map[string]any{"type": "string"},
				},
				"required": []string{"command"},
			},
		},
		{
			Name:        "pty_send",
			Description: "Write input text or special keys to an open PTY session and drain output.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pty_id":         map[string]any{"type": "string"},
					"input":          map[string]any{"type": "string"},
					"append_newline": map[string]any{"type": "boolean"},
					"keys":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"idle_ms":        map[string]any{"type": "integer"},
					"max_wait_ms":    map[string]any{"type": "integer"},
					"expect":         map[string]any{"type": "string"},
				},
				"required": []string{"pty_id"},
			},
		},
		{
			Name:        "pty_read",
			Description: "Read buffered ANSI-stripped output from an open PTY session.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pty_id":      map[string]any{"type": "string"},
					"idle_ms":     map[string]any{"type": "integer"},
					"max_wait_ms": map[string]any{"type": "integer"},
					"expect":      map[string]any{"type": "string"},
				},
				"required": []string{"pty_id"},
			},
		},
		{
			Name:        "pty_close",
			Description: "Close a PTY session and terminate its child process.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pty_id": map[string]any{"type": "string"},
				},
				"required": []string{"pty_id"},
			},
		},
	}
}

func Subagent() []Declaration {
	return []Declaration{
		{
			Name:        "subagent",
			Description: "Delegate a focused sub-task to an isolated child agent session with its own fresh context window.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt":   map[string]any{"type": "string", "description": "Self-contained task prompt for the subagent"},
					"profile":  map[string]any{"type": "string", "description": "Optional frozen EffectiveProfile directory (defaults to parent profile)"},
					"work_dir": map[string]any{"type": "string", "description": "Optional working directory (defaults to parent work_dir)"},
				},
				"required": []string{"prompt"},
			},
		},
	}
}

func Web() []Declaration {
	return []Declaration{
		{
			Name:        "web_fetch",
			Description: "Fetch an HTTP/HTTPS URL and return readable text (HTML tags stripped) with status code and final URL.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":       map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch"},
					"max_chars": map[string]any{"type": "integer", "description": "Maximum characters to return (default 16000, max 65536)"},
				},
				"required": []string{"url"},
			},
		},
	}
}

// Package toolschema is the single source of truth for built-in Layer 1 tool declarations
// shared by ext/compiler (`tool_sets`), ext/runtime, and ext/relay-tool-* (`--list-tools`).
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

var sets = map[string]func() []Declaration{
	"fs": FS, "shell": Shell, "pty": PTY, "subagent": Subagent, "web": Web,
}

func Set(name string) ([]Declaration, error) {
	if fn := sets[strings.ToLower(strings.TrimSpace(name))]; fn != nil {
		return fn(), nil
	}
	return nil, fmt.Errorf("unknown tool_set %q (supported: fs, shell, pty, subagent, web)", name)
}

func p(typ, desc string) map[string]any {
	m := map[string]any{"type": typ}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func obj(req []string, kv ...any) map[string]any {
	props := make(map[string]any, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		props[kv[i].(string)] = kv[i+1]
	}
	m := map[string]any{"type": "object", "properties": props}
	if len(req) > 0 {
		m["required"] = req
	}
	return m
}

func FS() []Declaration {
	return []Declaration{
		{"read_file", "Read a UTF-8 text file with 1-indexed line numbers. Supports offset (1-based line) and limit (max lines).", obj([]string{"path"},
			"path", p("string", "File path (relative to work_dir or absolute)"),
			"offset", p("integer", "1-indexed start line (default 1)"),
			"limit", p("integer", "Max lines to return (default 200, max 2000)"),
		)},
		{"write_file", "Atomically create or overwrite a file with exact UTF-8 content, creating parent directories if needed.", obj([]string{"path", "content"},
			"path", p("string", "File path"),
			"content", p("string", "Complete file content"),
		)},
		{"edit_file", "Replace exact text in a file. Fails unless old_string matches uniquely (or replace_all is true).", obj([]string{"path", "old_string", "new_string"},
			"path", p("string", "File path"),
			"old_string", p("string", "Exact substring to replace"),
			"new_string", p("string", "Replacement substring"),
			"replace_all", p("boolean", "Replace all occurrences instead of requiring uniqueness"),
		)},
		{"glob", "Find files matching a glob pattern (supports ** for recursive directory matching), ignoring .git and node_modules.", obj([]string{"pattern"},
			"pattern", p("string", "Glob pattern (e.g. **/*.go, src/*.ts)"),
			"path", p("string", "Optional base directory (default work_dir)"),
		)},
		{"grep", "Search file contents using a regular expression, returning path:line:text matches.", obj([]string{"pattern"},
			"pattern", p("string", "Regular expression pattern"),
			"path", p("string", "Optional file or directory to search (default work_dir)"),
			"glob", p("string", "Optional filename glob filter (e.g. *.go)"),
			"case_insensitive", p("boolean", "Case-insensitive regex matching"),
			"max_results", p("integer", "Max matching lines (default 100, max 500)"),
		)},
	}
}

func Shell() []Declaration {
	return []Declaration{
		{"bash", "Execute a shell command in the workspace, with optional background job management (action=run|poll|wait|kill).", obj(nil,
			"command", p("string", "Shell command to run (required for action=run)"),
			"action", p("string", "run (default), poll, wait, or kill"),
			"job_id", p("string", "Background job ID for poll/wait/kill"),
			"timeout_ms", p("integer", "Command timeout in milliseconds"),
			"soft_timeout_ms", p("integer", "Auto-background after soft_timeout_ms and return job_id"),
			"run_in_background", p("boolean", "Start command in background immediately and return job_id"),
		)},
	}
}

func PTY() []Declaration {
	strArr := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	strMap := map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}
	return []Declaration{
		{"pty_open", "Open an interactive PTY session for REPLs, debuggers, or TUIs.", obj([]string{"command"},
			"command", p("string", "Executable or shell command"),
			"args", strArr,
			"cwd", p("string", "Working directory"),
			"env", strMap,
			"cols", p("integer", ""),
			"rows", p("integer", ""),
			"idle_ms", p("integer", ""),
			"max_wait_ms", p("integer", ""),
			"expect", p("string", ""),
		)},
		{"pty_send", "Write input text or special keys to an open PTY session and drain output.", obj([]string{"pty_id"},
			"pty_id", p("string", ""),
			"input", p("string", ""),
			"append_newline", p("boolean", ""),
			"keys", strArr,
			"idle_ms", p("integer", ""),
			"max_wait_ms", p("integer", ""),
			"expect", p("string", ""),
		)},
		{"pty_read", "Read buffered ANSI-stripped output from an open PTY session.", obj([]string{"pty_id"},
			"pty_id", p("string", ""),
			"idle_ms", p("integer", ""),
			"max_wait_ms", p("integer", ""),
			"expect", p("string", ""),
		)},
		{"pty_list", "List active PTY sessions with their pty_id, command, running state, and idle time.", obj(nil)},
		{"pty_close", "Close a PTY session and terminate its child process.", obj([]string{"pty_id"},
			"pty_id", p("string", ""),
		)},
	}
}

func Subagent() []Declaration {
	return []Declaration{
		{"subagent", "Delegate a focused sub-task to an isolated child agent session with its own fresh context window.", obj([]string{"prompt"},
			"prompt", p("string", "Self-contained task prompt for the subagent"),
			"profile", p("string", "Optional frozen EffectiveProfile directory (defaults to parent profile)"),
			"work_dir", p("string", "Optional working directory (defaults to parent work_dir)"),
		)},
	}
}

func Web() []Declaration {
	return []Declaration{
		{"web_fetch", "Fetch an HTTP/HTTPS URL and return readable text (HTML tags stripped) with status code and final URL.", obj([]string{"url"},
			"url", p("string", "HTTP or HTTPS URL to fetch"),
			"max_chars", p("integer", "Maximum characters to return (default 16000, max 65536)"),
		)},
	}
}

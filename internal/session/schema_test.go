package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadComponentToolRuntimeDefinitionsFromToolsJSON(t *testing.T) {
	componentDir := t.TempDir()
	writeFile(t, filepath.Join(componentDir, "tools.json"), `{
  "toolRuntimes": {
    "pty": {
      "type": "resident-jsonl",
      "command": "./scripts/pty-runtime",
      "args": ["--stdio"],
      "cwd": ".",
      "env": {"PTY_MODE": "raw"},
      "tools": {
        "pty_exec": {
          "description": "Execute a command.",
          "parameters": {"type": "object"},
          "approval": "always"
        }
      }
    }
  }
}`)

	defs, err := readComponentToolRuntimeDefinitions(componentDir)
	if err != nil {
		t.Fatalf("readComponentToolRuntimeDefinitions: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("runtime count = %d, want 1", len(defs))
	}
	def := defs[0]
	if def.Name != "pty" {
		t.Fatalf("runtime name = %q, want pty", def.Name)
	}
	if got := def.Process.Argv(def.BaseDir)[0]; got != filepath.Join(componentDir, "scripts/pty-runtime") {
		t.Fatalf("argv[0] = %q", got)
	}
	if def.Process.Args[0] != "--stdio" {
		t.Fatalf("args = %v", def.Process.Args)
	}
	if def.Process.Env["PTY_MODE"] != "raw" {
		t.Fatalf("env = %v", def.Process.Env)
	}
	if len(def.Tools) != 1 || def.Tools[0].Name != "pty_exec" {
		t.Fatalf("tools = %#v", def.Tools)
	}
	if def.Tools[0].Approval != "always" {
		t.Fatalf("approval = %q", def.Tools[0].Approval)
	}
}

func TestHookScriptsFromHooksJSON(t *testing.T) {
	profileDir := t.TempDir()
	componentDir := filepath.Join(profileDir, "components", "safety")
	if err := os.MkdirAll(componentDir, 0755); err != nil {
		t.Fatalf("mkdir component: %v", err)
	}
	writeFile(t, filepath.Join(componentDir, "hooks.json"), `{
  "hooks": {
    "pre_provider": {
      "redactSecrets": {
        "type": "stdio",
        "command": "./redact",
        "timeoutSec": 3,
        "onFail": "block"
      }
    }
  }
}`)

	w := &Workspace{ProfileComponentsDir: filepath.Join(profileDir, "components")}
	entries, err := w.HookScripts(HookPreProvider)
	if err != nil {
		t.Fatalf("HookScripts: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("hook count = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Name != "redactSecrets" || entry.OnFail != "block" || entry.Timeout != 3 {
		t.Fatalf("entry = %#v", entry)
	}
	if got := entry.Process.Argv(entry.BaseDir)[0]; got != filepath.Join(componentDir, "redact") {
		t.Fatalf("argv[0] = %q", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

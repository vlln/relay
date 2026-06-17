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
          "parameters": {"type": "object"}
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
}

func TestToolRuntimeInputSchemaIsNormalizedToParameters(t *testing.T) {
	componentDir := t.TempDir()
	writeFile(t, filepath.Join(componentDir, "tools.json"), `{
  "toolRuntimes": {
    "legacy": {
      "type": "resident-jsonl",
      "command": "/abs/runtime",
      "tools": {
        "legacy_exec": {
          "description": "Legacy schema field.",
          "input_schema": {"type": "object"}
        }
      }
    }
  }
}`)

	defs, err := readComponentToolRuntimeDefinitions(componentDir)
	if err != nil {
		t.Fatalf("readComponentToolRuntimeDefinitions: %v", err)
	}
	if len(defs) != 1 || len(defs[0].Tools) != 1 {
		t.Fatalf("defs = %#v", defs)
	}
	tool := defs[0].Tools[0]
	if tool.Parameters == nil || tool.Parameters["type"] != "object" {
		t.Fatalf("parameters = %#v", tool.Parameters)
	}
	if tool.InputSchema != nil {
		t.Fatalf("input_schema should be normalized away: %#v", tool)
	}
}

func TestReadProfileToolRuntimeDefinitionsFromRootToolsJSON(t *testing.T) {
	profileDir := t.TempDir()
	writeFile(t, filepath.Join(profileDir, "tools.json"), `{
  "toolRuntimes": {
    "pty": {
      "type": "resident-jsonl",
      "command": "/abs/pty-runtime",
      "args": ["--stdio"],
      "cwd": "/abs/work",
      "component": "pty",
      "tools": {
        "pty_exec": {
          "description": "Execute a command.",
          "parameters": {"type": "object"}
        }
      }
    }
  }
}`)

	defs, err := readProfileToolRuntimeDefinitions(profileDir)
	if err != nil {
		t.Fatalf("readProfileToolRuntimeDefinitions: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("runtime count = %d, want 1", len(defs))
	}
	def := defs[0]
	if def.Component != "pty" {
		t.Fatalf("component = %q, want pty", def.Component)
	}
	if got := def.Process.Argv(def.BaseDir)[0]; got != "/abs/pty-runtime" {
		t.Fatalf("argv[0] = %q", got)
	}
	if got := def.Process.WorkingDir(def.BaseDir); got != "/abs/work" {
		t.Fatalf("cwd = %q", got)
	}
}

func TestToolRuntimeStorageUsesComponentPrivateDir(t *testing.T) {
	sessionDir := t.TempDir()
	w := &Workspace{
		SessionDir:      sessionDir,
		PrivateDir:      filepath.Join(sessionDir, "private"),
		SessionToolsDir: filepath.Join(sessionDir, "tools"),
	}
	def := &ToolPackageDefinition{Name: "pty", Component: "terminal"}

	runtimeDir := w.ToolRuntimeDirFor(def)
	kernelStream := w.ToolKernelStreamFileFor(def)
	artifactDir := w.ToolRuntimeArtifactDirFor(def)

	assertEqualPath(t, runtimeDir, filepath.Join(sessionDir, "private", "terminal", "tools", "pty", "runtime"))
	assertEqualPath(t, kernelStream, filepath.Join(sessionDir, "private", "terminal", "tools", "pty", "kernel", "stream.jsonl"))
	assertEqualPath(t, artifactDir, filepath.Join(sessionDir, "private", "terminal", "tools", "pty", "runtime", "artifacts"))
	if _, err := os.Stat(kernelStream); err != nil {
		t.Fatalf("kernel stream missing: %v", err)
	}
}

func assertEqualPath(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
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
    "SessionStart": {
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
	entries, err := w.HookScripts(HookSessionStart)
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

func TestHookScriptsFromRootHooksJSON(t *testing.T) {
	profileDir := t.TempDir()
	writeFile(t, filepath.Join(profileDir, "hooks.json"), `{
  "hooks": {
    "SessionStart": {
      "redactSecrets": {
        "type": "stdio",
        "command": "/abs/redact",
        "component": "safety",
        "timeoutSec": 3,
        "onFail": "block"
      }
    }
  }
}`)

	w := &Workspace{ProfileDir: profileDir}
	entries, err := w.HookScripts(HookSessionStart)
	if err != nil {
		t.Fatalf("HookScripts: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("hook count = %d, want 1", len(entries))
	}
	entry := entries[0]
	if got := entry.Process.Argv(entry.BaseDir)[0]; got != "/abs/redact" {
		t.Fatalf("argv[0] = %q", got)
	}
}

func TestHookScriptsMergesRootAndComponentHooks(t *testing.T) {
	profileDir := t.TempDir()
	componentDir := filepath.Join(profileDir, "components", "safety")
	if err := os.MkdirAll(componentDir, 0755); err != nil {
		t.Fatalf("mkdir component: %v", err)
	}
	writeFile(t, filepath.Join(profileDir, "hooks.json"), `{
  "hooks": {
    "SessionStart": {
      "rootHook": {
        "type": "stdio",
        "command": "/abs/root"
      }
    }
  }
}`)
	writeFile(t, filepath.Join(componentDir, "hooks.json"), `{
  "hooks": {
    "SessionStart": {
      "componentHook": {
        "type": "stdio",
        "command": "./component"
      }
    }
  }
}`)

	w := &Workspace{ProfileDir: profileDir, ProfileComponentsDir: filepath.Join(profileDir, "components")}
	entries, err := w.HookScripts(HookSessionStart)
	if err != nil {
		t.Fatalf("HookScripts: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("hook count = %d, want 2: %#v", len(entries), entries)
	}
	if entries[0].Name != "rootHook" || entries[1].Name != "componentHook" {
		t.Fatalf("entries = %#v", entries)
	}
	if got := entries[1].Process.Argv(entries[1].BaseDir)[0]; got != filepath.Join(componentDir, "component") {
		t.Fatalf("component argv[0] = %q", got)
	}
}

func TestHookScriptsSupportsOrderMatcherAndDocumentedSlotNames(t *testing.T) {
	profileDir := t.TempDir()
	writeFile(t, filepath.Join(profileDir, "hooks.json"), `{
  "hooks": {
    "PreToolUse": {
      "late": {
        "type": "stdio",
        "command": "/abs/late",
        "order": 10,
        "matcher": "bash|write"
      },
      "early": {
        "type": "stdio",
        "command": "/abs/early",
        "order": 1,
        "matcher": "bash"
      }
    }
  }
}`)

	w := &Workspace{ProfileDir: profileDir}
	entries, err := w.HookScripts(HookPreTool)
	if err != nil {
		t.Fatalf("HookScripts: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("hook count = %d, want 2", len(entries))
	}
	if entries[0].Name != "early" || entries[0].Order != 1 || entries[0].Matcher != "bash" {
		t.Fatalf("first entry = %#v", entries[0])
	}
	if entries[1].Name != "late" || entries[1].Order != 10 || entries[1].Matcher != "bash|write" {
		t.Fatalf("second entry = %#v", entries[1])
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

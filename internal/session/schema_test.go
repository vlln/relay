package session

import (
	"os"
	"path/filepath"
	"testing"
)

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
		SessionDir: sessionDir,
		PrivateDir: filepath.Join(sessionDir, "private"),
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
	writeFile(t, filepath.Join(profileDir, "hooks.json"), `{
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

	w := &Workspace{ProfileDir: profileDir}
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
	if got := entry.Process.Argv(entry.BaseDir)[0]; got != filepath.Join(profileDir, "redact") {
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

func TestHookScriptsReadsOnlyMaterializedRootHooks(t *testing.T) {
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
	if len(entries) != 1 {
		t.Fatalf("hook count = %d, want 1: %#v", len(entries), entries)
	}
	if entries[0].Name != "rootHook" {
		t.Fatalf("entries = %#v", entries)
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

package hooks_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"relay/ext/hooks"
)

func TestHooksPreToolUseAllowAndBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test uses POSIX sh")
	}
	r := hooks.NewRunner(hooks.Config{
		PreToolUse: []hooks.Hook{
			{
				Matcher: "bash|edit",
				Command: `grep -q "rm -rf" && { echo "destructive command forbidden" >&2; exit 2; } || exit 0`,
			},
		},
	})

	ok, reason := r.RunPreToolUse(context.Background(), hooks.Event{
		ToolName:  "bash",
		ToolInput: map[string]any{"command": "go test ./..."},
	})
	if !ok || reason != "" {
		t.Fatalf("expected safe bash command allowed, got ok=%v reason=%q", ok, reason)
	}

	ok, reason = r.RunPreToolUse(context.Background(), hooks.Event{
		ToolName:  "bash",
		ToolInput: map[string]any{"command": "rm -rf /tmp/foo"},
	})
	if ok || !strings.Contains(reason, "destructive command forbidden") {
		t.Fatalf("expected blocked with reason, got ok=%v reason=%q", ok, reason)
	}

	// Non-matching tool is skipped even if payload contains rm -rf.
	ok, reason = r.RunPreToolUse(context.Background(), hooks.Event{
		ToolName:  "read",
		ToolInput: map[string]any{"path": "rm -rf"},
	})
	if !ok {
		t.Fatalf("expected non-matching tool read allowed, got reason=%q", reason)
	}
}

func TestHooksLoadMergeAndRunPostAndTurnEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test uses POSIX sh")
	}
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "relay-home")
	workDir := filepath.Join(tmp, "proj")
	if err := os.MkdirAll(relayHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	postLog := filepath.Join(tmp, "post.json")
	turnLog := filepath.Join(tmp, "turn.json")

	globalCfg := map[string]any{
		"hooks": map[string]any{
			"post_tool_use": []map[string]any{
				{"matcher": "write", "command": "cat > " + postLog},
			},
		},
	}
	projCfg := map[string]any{
		"hooks": map[string]any{
			"turn_end": []map[string]any{
				{"command": "cat > " + turnLog},
			},
		},
	}
	gb, _ := json.Marshal(globalCfg)
	pb, _ := json.Marshal(projCfg)
	if err := os.WriteFile(filepath.Join(relayHome, "config.json"), gb, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".relay", "config.json"), pb, 0o644); err != nil {
		t.Fatal(err)
	}

	r, err := hooks.Load(relayHome, workDir)
	if err != nil {
		t.Fatalf("hooks.Load: %v", err)
	}
	if warns := r.RunPostToolUse(context.Background(), hooks.Event{Cwd: workDir, ToolName: "write", Output: "ok"}); len(warns) != 0 {
		t.Fatalf("unexpected post_tool_use warns: %v", warns)
	}
	if warns := r.RunTurnEnd(context.Background(), hooks.Event{Cwd: workDir, Status: "completed", ActiveLeafID: "leaf123"}); len(warns) != 0 {
		t.Fatalf("unexpected turn_end warns: %v", warns)
	}

	postRaw, err := os.ReadFile(postLog)
	if err != nil || !strings.Contains(string(postRaw), `"tool_name":"write"`) {
		t.Fatalf("unexpected post log: %q err=%v", string(postRaw), err)
	}
	turnRaw, err := os.ReadFile(turnLog)
	if err != nil || !strings.Contains(string(turnRaw), `"active_leaf_id":"leaf123"`) {
		t.Fatalf("unexpected turn log: %q err=%v", string(turnRaw), err)
	}
}

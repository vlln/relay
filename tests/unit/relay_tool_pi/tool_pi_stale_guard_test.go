package relay_tool_pi_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/relay-tool-pi/app"
)

func TestPiStaleFileGuardPreventsMultiWindowClobber(t *testing.T) {
	dir := t.TempDir()
	h := app.NewHandler(dir)
	ctx := context.Background()

	target := filepath.Join(dir, "shared.go")
	if err := os.WriteFile(target, []byte("package main\n\nconst version = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Agent A reads shared.go.
	if out, isErr := h(ctx, "read", map[string]any{"path": "shared.go"}, nil); isErr || !strings.Contains(out, "version = 1") {
		t.Fatalf("initial read failed: isErr=%v out=%q", isErr, out)
	}

	// Another Herdr window modifies shared.go on disk.
	otherWindowContent := "package main\n\nconst version = 1\nconst fromOtherWindow = true\n"
	if err := os.WriteFile(target, []byte(otherWindowContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Agent A's stale edit must be rejected without clobbering the other window's write.
	msg, isErr := h(ctx, "edit", map[string]any{
		"path": "shared.go",
		"edits": []any{
			map[string]any{"oldText": "version = 1", "newText": "version = 2"},
		},
	}, nil)
	if !isErr || !strings.Contains(msg, "modified externally") {
		t.Fatalf("expected stale-file rejection on edit, got isErr=%v msg=%q", isErr, msg)
	}
	if raw, _ := os.ReadFile(target); string(raw) != otherWindowContent {
		t.Fatalf("stale edit modified disk file: %q", string(raw))
	}

	// Agent A's stale write must also be rejected.
	msg, isErr = h(ctx, "write", map[string]any{
		"path":    "shared.go",
		"content": "package main\n\nconst clobbered = true\n",
	}, nil)
	if !isErr || !strings.Contains(msg, "modified externally") {
		t.Fatalf("expected stale-file rejection on write, got isErr=%v msg=%q", isErr, msg)
	}
	if raw, _ := os.ReadFile(target); string(raw) != otherWindowContent {
		t.Fatalf("stale write modified disk file: %q", string(raw))
	}

	// Once Agent A re-reads shared.go, consecutive edits by Agent A succeed cleanly.
	if _, isErr := h(ctx, "read", map[string]any{"path": "shared.go"}, nil); isErr {
		t.Fatalf("re-read failed")
	}
	if msg, isErr := h(ctx, "edit", map[string]any{
		"path": "shared.go",
		"edits": []any{
			map[string]any{"oldText": "version = 1", "newText": "version = 2"},
		},
	}, nil); isErr {
		t.Fatalf("edit after re-read failed: %s", msg)
	}
	if msg, isErr := h(ctx, "edit", map[string]any{
		"path": "shared.go",
		"edits": []any{
			map[string]any{"oldText": "version = 2", "newText": "version = 3"},
		},
	}, nil); isErr {
		t.Fatalf("consecutive self-edit failed: %s", msg)
	}
	raw, _ := os.ReadFile(target)
	if !strings.Contains(string(raw), "version = 3") || !strings.Contains(string(raw), "fromOtherWindow = true") {
		t.Fatalf("unexpected final content: %q", string(raw))
	}
}

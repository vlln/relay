package relay_tool_pi_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/relay-tool-pi/app"
)

func TestPiToolsWriteReadEditBash(t *testing.T) {
	dir := t.TempDir()
	h := app.NewHandler(dir)
	ctx := context.Background()

	// write creates parent dirs
	msg, isErr := h(ctx, "write", map[string]any{
		"path":    "sub/hello.txt",
		"content": "line1\nline2\nline3\nline4\n",
	}, nil)
	if isErr {
		t.Fatalf("write failed: %s", msg)
	}

	// read with offset/limit
	got, isErr := h(ctx, "read", map[string]any{
		"path":   "sub/hello.txt",
		"offset": float64(2),
		"limit":  float64(2),
	}, nil)
	if isErr {
		t.Fatalf("read failed: %s", got)
	}
	if !strings.HasPrefix(got, "line2\nline3\n\n[") {
		t.Fatalf("unexpected read output: %q", got)
	}

	// edit with two disjoint replacements matched against original file
	msg, isErr = h(ctx, "edit", map[string]any{
		"path": "sub/hello.txt",
		"edits": []any{
			map[string]any{"oldText": "line1", "newText": "ONE"},
			map[string]any{"oldText": "line4", "newText": "FOUR"},
		},
	}, nil)
	if isErr {
		t.Fatalf("edit failed: %s", msg)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "sub/hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "ONE\nline2\nline3\nFOUR\n" {
		t.Fatalf("unexpected edited content: %q", string(raw))
	}

	// overlapping edits must fail
	_, isErr = h(ctx, "edit", map[string]any{
		"path": "sub/hello.txt",
		"edits": []any{
			map[string]any{"oldText": "ONE\nline2", "newText": "X"},
			map[string]any{"oldText": "line2\nline3", "newText": "Y"},
		},
	}, nil)
	if !isErr {
		t.Fatalf("expected error for overlapping edits")
	}

	// bash executes in workDir
	out, isErr := h(ctx, "bash", map[string]any{
		"command": "cat sub/hello.txt | head -n 1",
	}, nil)
	if isErr || strings.TrimSpace(out) != "ONE" {
		t.Fatalf("unexpected bash result: isErr=%v out=%q", isErr, out)
	}
}

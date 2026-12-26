package relay_tool_fs_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestRelayToolFSSizeCapsAndUTF8SafeTruncation(t *testing.T) {
	workDir := t.TempDir()

	// Create a 20 MiB sparse file (uses ~0 disk blocks) to test OOM guards quickly.
	hugePath := filepath.Join(workDir, "huge.log")
	f, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(20 << 20); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// Create a UTF-8 file with a multi-byte Chinese line > 2100 bytes.
	utf8Line := "MARKER_" + strings.Repeat("中文", 500) // 7 + 3000 bytes
	utf8Path := filepath.Join(workDir, "utf8.txt")
	if err := os.WriteFile(utf8Path, []byte(utf8Line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fsBin := testutil.BuildBinary(t, "ext/relay-tool-fs")
	reg := runtime.NewRegistry()
	reg.RegisterExternal("fs", runtime.ExternalToolConfig{
		Name:      "fs",
		Command:   fsBin,
		Args:      []string{"--work-dir", workDir},
		TimeoutMs: 10000,
		Tools:     []string{"read_file", "edit_file", "grep"},
	})
	defer reg.Close()

	// 1. read_file rejects oversized file cleanly without loading 20 MiB into RAM.
	resReadHuge, _ := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "fs-1",
		Name:  "read_file",
		Input: map[string]any{"path": "huge.log"},
	}}, nil, nil)
	if len(resReadHuge) != 1 || !resReadHuge[0].IsError || !strings.Contains(resReadHuge[0].Content, "too large") {
		t.Fatalf("expected oversized read_file error, got %#v", resReadHuge)
	}

	// 2. edit_file rejects oversized file cleanly.
	resEditHuge, _ := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "fs-2",
		Name:  "edit_file",
		Input: map[string]any{"path": "huge.log", "old_string": "a", "new_string": "b"},
	}}, nil, nil)
	if len(resEditHuge) != 1 || !resEditHuge[0].IsError || !strings.Contains(resEditHuge[0].Content, "too large") {
		t.Fatalf("expected oversized edit_file error, got %#v", resEditHuge)
	}

	// 3. read_file truncates long multi-byte UTF-8 line on valid rune boundary.
	resUTF8, _ := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "fs-3",
		Name:  "read_file",
		Input: map[string]any{"path": "utf8.txt"},
	}}, nil, nil)
	if len(resUTF8) != 1 || resUTF8[0].IsError {
		t.Fatalf("read_file utf8 failed: %#v", resUTF8)
	}
	if !strings.Contains(resUTF8[0].Content, "[truncated]") || !utf8.ValidString(resUTF8[0].Content) {
		t.Fatalf("expected valid UTF-8 truncated output, valid=%v", utf8.ValidString(resUTF8[0].Content))
	}

	// 4. grep skips huge.log without OOM and truncates matched UTF-8 line cleanly.
	resGrep, _ := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "fs-4",
		Name:  "grep",
		Input: map[string]any{"pattern": "MARKER_"},
	}}, nil, nil)
	if len(resGrep) != 1 || resGrep[0].IsError {
		t.Fatalf("grep failed: %#v", resGrep)
	}
	if !strings.Contains(resGrep[0].Content, "utf8.txt:1:MARKER_") || !utf8.ValidString(resGrep[0].Content) {
		t.Fatalf("expected valid UTF-8 grep match in utf8.txt, got %q (valid=%v)", resGrep[0].Content, utf8.ValidString(resGrep[0].Content))
	}
}

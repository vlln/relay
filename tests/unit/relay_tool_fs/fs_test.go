package relay_tool_fs_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"testing"
	"time"
)

func TestRelayToolFSAndParallelExecute(t *testing.T) {
	tmp := t.TempDir()
	fsBin := testutil.BuildBinary(t, "ext/relay-tool-fs")

	// Verify --list-tools outputs valid JSON declarations for all 5 tools.
	listOut, err := exec.Command(fsBin, "--list-tools").CombinedOutput()
	if err != nil {
		t.Fatalf("--list-tools failed: %v\n%s", err, string(listOut))
	}
	var decls []map[string]any
	if err := json.Unmarshal(listOut, &decls); err != nil || len(decls) != 5 {
		t.Fatalf("expected 5 tool declarations, got %d (err=%v)", len(decls), err)
	}

	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(workDir, ".git", "ignored.go"), []byte("package ignored\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644)

	t.Setenv("RELAY_TOOL_FS", fsBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultFS(5*time.Second, workDir)
	defer reg.Close()

	ctx := context.Background()
	// 1. write_file
	res, aborted := reg.Execute(ctx, []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "c1",
		Name:  "write_file",
		Input: map[string]any{"path": "sub/hello.go", "content": "package sub\n\nfunc Hello() string {\n\treturn \"v1\"\n}\n"},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("write_file failed: %#v", res)
	}

	// 2. edit_file (unique match) + parallel read_file + binary guard
	res, aborted = reg.Execute(ctx, []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "c2",
		Name:  "edit_file",
		Input: map[string]any{"path": "sub/hello.go", "old_string": `return "v1"`, "new_string": `return "v2"`},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("edit_file failed: %#v", res)
	}

	// Parallel batch: read_file + glob + grep + binary read_file (should error cleanly)
	res, aborted = reg.Execute(ctx, []trace.Block{
		{Type: trace.BlockToolUse, ID: "p1", Name: "read_file", Input: map[string]any{"path": "sub/hello.go", "offset": 3, "limit": 2}},
		{Type: trace.BlockToolUse, ID: "p2", Name: "glob", Input: map[string]any{"pattern": "**/*.go"}},
		{Type: trace.BlockToolUse, ID: "p3", Name: "grep", Input: map[string]any{"pattern": "v2", "glob": "*.go"}},
		{Type: trace.BlockToolUse, ID: "p4", Name: "read_file", Input: map[string]any{"path": "bin.dat"}},
	}, nil, nil)
	if aborted || len(res) != 4 {
		t.Fatalf("parallel batch failed: aborted=%v res=%#v", aborted, res)
	}
	if res[0].ToolUseID != "p1" || res[0].IsError || !strings.Contains(res[0].Content, `3: func Hello()`) || !strings.Contains(res[0].Content, `4: 	return "v2"`) {
		t.Fatalf("read_file mismatch: %#v", res[0])
	}
	if res[1].ToolUseID != "p2" || res[1].IsError || strings.TrimSpace(res[1].Content) != "sub/hello.go" {
		t.Fatalf("glob mismatch (must ignore .git): %#v", res[1])
	}
	if res[2].ToolUseID != "p3" || res[2].IsError || !strings.Contains(res[2].Content, "sub/hello.go:4:") {
		t.Fatalf("grep mismatch: %#v", res[2])
	}
	if res[3].ToolUseID != "p4" || !res[3].IsError || !strings.Contains(res[3].Content, "binary") {
		t.Fatalf("expected binary read_file error, got %#v", res[3])
	}
}

// TestPropertyFSAndShellInvariants probes edge cases in relay-tool-fs (empty files,
// binary files in grep, read_file offset beyond EOF) and runtime.
func TestPropertyFSAndShellInvariants(t *testing.T) {
	fsBin := testutil.BuildBinary(t, "ext/relay-tool-fs")
	workDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(workDir, "empty.txt"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "two.txt"), []byte("line1\nline2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "bin.png"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x00}, 0o644)

	t.Setenv("RELAY_TOOL_FS", fsBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultFS(5*time.Second, workDir)
	defer reg.Close()

	calls := []trace.Block{
		{Type: trace.BlockToolUse, ID: "1", Name: "read_file", Input: map[string]any{"path": "empty.txt"}},
		{Type: trace.BlockToolUse, ID: "2", Name: "read_file", Input: map[string]any{"path": "two.txt", "offset": 999}},
		{Type: trace.BlockToolUse, ID: "3", Name: "grep", Input: map[string]any{"pattern": "PNG"}},
		{Type: trace.BlockToolUse, ID: "4", Name: "edit_file", Input: map[string]any{"path": "two.txt", "old_string": "", "new_string": "x"}},
	}
	res, ab := reg.Execute(context.Background(), calls, nil, nil)
	if ab || len(res) != 4 {
		t.Fatalf("unexpected execute result: ab=%v len=%d", ab, len(res))
	}
	if res[0].IsError {
		t.Fatalf("reading empty.txt should succeed, got %#v", res[0])
	}
	if !res[3].IsError {
		t.Fatalf("edit_file with empty old_string must fail, got %#v", res[3])
	}
}

func TestEditFileMultilineLFOnCRLFFile(t *testing.T) {
	workDir := t.TempDir()
	crlfPath := filepath.Join(workDir, "win.py")
	if err := os.WriteFile(crlfPath, []byte("def a():\r\n    x = 1\r\n    return x\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TOOL_FS", testutil.BuildBinary(t, "ext/relay-tool-fs"))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultFS(5*time.Second, workDir)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "crlf_ml", Name: "edit_file",
		Input: map[string]any{
			"path":       "win.py",
			"old_string": "def a():\n    x = 1",
			"new_string": "def a():\n    x = 2",
		},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("multiline CRLF edit failed: aborted=%v res=%#v", aborted, res)
	}
	got, _ := os.ReadFile(crlfPath)
	if string(got) != "def a():\r\n    x = 2\r\n    return x\r\n" {
		t.Fatalf("expected CRLF preserved, got %q", string(got))
	}
}

func TestRelayToolFS_BlocksEscapeAndSymlinkTraversal(t *testing.T) {
	tmp := t.TempDir()
	fsBin := testutil.BuildBinary(t, "ext/relay-tool-fs")

	outsideFile := filepath.Join(tmp, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET_OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(workDir, "escape_link.txt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	t.Setenv("RELAY_TOOL_FS", fsBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultFS(5*time.Second, workDir)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{
		{Type: trace.BlockToolUse, ID: "e1", Name: "read_file", Input: map[string]any{"path": "../secret.txt"}},
		{Type: trace.BlockToolUse, ID: "e2", Name: "read_file", Input: map[string]any{"path": outsideFile}},
		{Type: trace.BlockToolUse, ID: "e3", Name: "read_file", Input: map[string]any{"path": "escape_link.txt"}},
		{Type: trace.BlockToolUse, ID: "e4", Name: "write_file", Input: map[string]any{"path": "../pwn.txt", "content": "nope"}},
	}, nil, nil)
	if aborted || len(res) != 4 {
		t.Fatalf("unexpected result: aborted=%v res=%#v", aborted, res)
	}
	for i, r := range res {
		if !r.IsError || !strings.Contains(r.Content, "escapes workspace") {
			t.Fatalf("case %d: expected workspace escape error, got %#v", i, r)
		}
		if strings.Contains(r.Content, "TOP_SECRET_OUTSIDE") {
			t.Fatalf("case %d: leaked outside secret", i)
		}
	}
	if _, err := os.Stat(filepath.Join(tmp, "pwn.txt")); err == nil {
		t.Fatal("write_file escaped workspace and created ../pwn.txt")
	}
}

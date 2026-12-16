package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/boundary/testutil"
	"strings"
	"testing"
	"time"

	"relay/ext/runtime"
	"relay/internal/trace"
)

func TestRelayCompactCooldownAndPreserveUserTurn(t *testing.T) {
	tmp := t.TempDir()
	compactBin := filepath.Join(tmp, "relay-compact")
	if out, err := exec.Command("go", "build", "-o", compactBin, "../../../ext/relay-compact").CombinedOutput(); err != nil {
		t.Fatalf("build relay-compact: %v\n%s", err, string(out))
	}

	// Turn 1 below threshold (20), turns 2..4 above threshold (100) with --cooldown 2:
	// - turn 2 compacts prior turn 1 while keeping u2 (first_kept_id="u2")
	// - turn 3 is skipped by cooldown (1/2)
	// - turn 4 compacts prior turns while keeping u4 (first_kept_id="u4")
	var lines []string
	toks := []int{20, 100, 100, 100}
	for i := 1; i <= 4; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"observation","id":"u%d","source":"user","content":[{"type":"text","text":"q%d"}]}}`, i, i))
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"action","id":"a%d","content":[{"type":"text","text":"r%d"}],"usage":{"total_tokens":%d}}}`, i, i, toks[i-1]))
	}
	cmd := exec.Command(compactBin, "--threshold", "50", "--cooldown", "2")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relay-compact failed: %v\n%s", err, string(out))
	}

	var emitted []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad json: %v", err)
		}
		emitted = append(emitted, m)
	}
	if len(emitted) != 2 {
		t.Fatalf("expected 2 compactions with cooldown=2, got %d: %#v", len(emitted), emitted)
	}
	if emitted[0]["first_kept_id"] != "u2" || emitted[1]["first_kept_id"] != "u4" {
		t.Fatalf("expected first_kept_id to preserve preceding user observation (u2, u4), got %v and %v", emitted[0]["first_kept_id"], emitted[1]["first_kept_id"])
	}
}

func TestRelayToolFSAndParallelExecute(t *testing.T) {
	tmp := t.TempDir()
	fsBin := filepath.Join(tmp, "relay-tool-fs")
	if out, err := exec.Command("go", "build", "-o", fsBin, "../../../ext/relay-tool-fs").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-fs: %v\n%s", err, string(out))
	}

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

func TestRelayToolSubagent(t *testing.T) {
	tmp := t.TempDir()
	relayBin := testutil.BuildRelay(t)
	subBin := filepath.Join(tmp, "relay-tool-subagent")
	if out, err := exec.Command("go", "build", "-o", subBin, "../../../ext/relay-tool-subagent").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-subagent: %v\n%s", err, string(out))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "sub1",
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "subagent-ok"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	t.Setenv("RELAY_TOOL_SUBAGENT", subBin)

	reg := runtime.NewRegistry()
	reg.RegisterDefaultSubagent(15*time.Second, profDir, tmp, relayBin)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "s1",
		Name:  "subagent",
		Input: map[string]any{"prompt": "do child work"},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError || !strings.Contains(res[0].Content, "subagent-ok") {
		t.Fatalf("subagent failed: aborted=%v res=%#v", aborted, res)
	}

	// Verify recursion guard at RELAY_SUBAGENT_DEPTH=2
	t.Setenv("RELAY_SUBAGENT_DEPTH", "2")
	reg2 := runtime.NewRegistry()
	reg2.RegisterDefaultSubagent(5*time.Second, profDir, tmp, relayBin)
	defer reg2.Close()

	res2, _ := reg2.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "s2",
		Name:  "subagent",
		Input: map[string]any{"prompt": "too deep"},
	}}, nil, nil)
	if len(res2) != 1 || !res2[0].IsError || !strings.Contains(res2[0].Content, "recursion limit") {
		t.Fatalf("expected recursion limit error, got %#v", res2)
	}
}

func TestRelayToolWeb(t *testing.T) {
	tmp := t.TempDir()
	webBin := filepath.Join(tmp, "relay-tool-web")
	if out, err := exec.Command("go", "build", "-o", webBin, "../../../ext/relay-tool-web").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-web: %v\n%s", err, string(out))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head><title>Doc</title><script>evil()</script><style>body{}</style></head><body><h1>Hello Relay</h1><p>World &amp; Agents</p></body></html>`)
	}))
	defer srv.Close()

	t.Setenv("RELAY_TOOL_WEB", webBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultWeb(5 * time.Second)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{
		{Type: trace.BlockToolUse, ID: "w1", Name: "web_fetch", Input: map[string]any{"url": srv.URL + "/doc"}},
		{Type: trace.BlockToolUse, ID: "w2", Name: "web_fetch", Input: map[string]any{"url": srv.URL + "/missing"}},
	}, nil, nil)
	if aborted || len(res) != 2 {
		t.Fatalf("unexpected web_fetch result: aborted=%v res=%#v", aborted, res)
	}
	if res[0].IsError || !strings.Contains(res[0].Content, "Hello Relay") || !strings.Contains(res[0].Content, "World & Agents") || strings.Contains(res[0].Content, "evil()") {
		t.Fatalf("unexpected HTML extraction: %#v", res[0])
	}
	if !res[1].IsError || !strings.Contains(res[1].Content, "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %#v", res[1])
	}
}

// TestPropertyFSAndShellInvariants probes edge cases in relay-tool-fs (empty files,
// binary files in grep, read_file offset beyond EOF) and runtime.
func TestPropertyFSAndShellInvariants(t *testing.T) {
	fsBin := filepath.Join(t.TempDir(), "relay-tool-fs")
	if out, err := exec.Command("go", "build", "-o", fsBin, "../../../ext/relay-tool-fs").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-fs: %v\n%s", err, out)
	}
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

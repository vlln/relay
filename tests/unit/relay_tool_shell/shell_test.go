package relay_tool_shell_test

import (
	"context"
	"os"
	"regexp"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"testing"
	"time"
)

func TestBash_SoftTimeoutAutoBackgroundAndPollAndKill(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "relay-tool-shell executes commands through POSIX sh -c")
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultShell(5*time.Second, "")
	defer reg.Close()

	// 1. Soft timeout -> auto-backgrounded without killing child
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c1", Name: "bash",
		Input: map[string]any{"command": "echo start; sleep 0.15; echo done", "soft_timeout_ms": 40},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("unexpected backgrounded result: aborted=%v res=%+v", aborted, res)
	}
	if !strings.HasPrefix(res[0].Content, `<runtime event="backgrounded" tool="bash"`) {
		t.Fatalf("expected backgrounded envelope, got: %s", res[0].Content)
	}
	jobID := extractAttr(res[0].Content, "job_id")
	if jobID == "" {
		t.Fatalf("missing job_id in: %s", res[0].Content)
	}

	// 2. Poll until exit -> receives delta ("done") and exit_code="0"
	res2, aborted2 := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c2", Name: "bash",
		Input: map[string]any{"job_id": jobID, "action": "wait", "timeout_ms": 2000},
	}}, nil, nil)
	if aborted2 || len(res2) != 1 || res2[0].IsError {
		t.Fatalf("unexpected exited result: aborted=%v res=%+v", aborted2, res2)
	}
	if !strings.HasPrefix(res2[0].Content, `<runtime event="exited" tool="bash"`) || !strings.Contains(res2[0].Content, "done") {
		t.Fatalf("expected exited envelope with 'done', got: %s", res2[0].Content)
	}

	// 3. Explicit background + kill
	res3, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c3", Name: "bash",
		Input: map[string]any{"command": "sleep 30", "run_in_background": true},
	}}, nil, nil)
	jobID2 := extractAttr(res3[0].Content, "job_id")
	if jobID2 == "" {
		t.Fatalf("missing job_id2 in: %s", res3[0].Content)
	}
	res4, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c4", Name: "bash",
		Input: map[string]any{"job_id": jobID2, "action": "kill"},
	}}, nil, nil)
	if !strings.HasPrefix(res4[0].Content, `<runtime event="killed" tool="bash"`) {
		t.Fatalf("expected killed envelope, got: %s", res4[0].Content)
	}
}

func TestBash_HeadTailTruncationAndLogFile(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "relay-tool-shell executes commands through POSIX sh -c")
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultShell(5*time.Second, "")
	defer reg.Close()

	// Emit ~40 KiB of deterministic text with distinct head & tail markers
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c_trunc", Name: "bash",
		Input: map[string]any{"command": `python3 -c 'print("HEAD_MARK_" + "A"*40000 + "_TAIL_MARK")'`},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("unexpected result: aborted=%v res=%+v", aborted, res)
	}
	out := res[0].Content
	if !strings.Contains(out, "HEAD_MARK_") || !strings.Contains(out, "_TAIL_MARK") {
		t.Fatalf("expected head and tail markers preserved, len=%d", len(out))
	}
	if !strings.Contains(out, `<runtime event="truncated" tool="bash"`) {
		t.Fatalf("expected truncated envelope in output")
	}
	logPath := extractAttr(out, "log_path")
	if logPath == "" {
		t.Fatalf("expected log_path in truncated envelope")
	}
	full, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read full log %s: %v", logPath, err)
	}
	if len(full) < 40000 {
		t.Fatalf("expected full log >= 40000 bytes, got %d", len(full))
	}
}

func extractAttr(s, key string) string {
	re := regexp.MustCompile(key + `="([^"]*)"`)
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func TestBash_BinaryAndMultibyteUTF8Truncation(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "relay-tool-shell executes commands through POSIX sh -c")
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultShell(5*time.Second, "")
	defer reg.Close()

	// Emit >16 KiB of 3-byte UTF-8 characters ('中') so naive byte slicing would split a rune.
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c_utf8", Name: "bash",
		Input: map[string]any{"command": `python3 -c 'print("头_" + "中"*8000 + "_尾")'`},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("unexpected result: aborted=%v res=%+v", aborted, res)
	}
	out := res[0].Content
	if !strings.Contains(out, "头_") || !strings.Contains(out, "_尾") {
		t.Fatalf("expected head and tail markers preserved")
	}
	if strings.ContainsRune(out, '\ufffd') {
		t.Fatalf("truncateHeadTail split a multi-byte UTF-8 rune, producing U+FFFD replacement character")
	}
}

func TestBash_ToolSchemaContractParams(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "relay-tool-shell executes commands through POSIX sh -c")
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultShell(5*time.Second, "")
	defer reg.Close()

	// Exercise the exact parameter names advertised by toolschema.Shell():
	// command, soft_timeout_ms, run_in_background, action="kill", job_id.
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s1", Name: "bash",
		Input: map[string]any{"command": "echo schema-ok", "timeout_ms": 2000},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError || !strings.Contains(res[0].Content, "schema-ok") {
		t.Fatalf("expected bash(command=...) to succeed, got aborted=%v res=%+v", aborted, res)
	}

	res2, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s2", Name: "bash",
		Input: map[string]any{"command": "sleep 30", "run_in_background": true},
	}}, nil, nil)
	jobID := extractAttr(res2[0].Content, "job_id")
	if jobID == "" {
		t.Fatalf("expected job_id from run_in_background=true, got: %s", res2[0].Content)
	}

	res3, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s3", Name: "bash",
		Input: map[string]any{"job_id": jobID, "action": "kill"},
	}}, nil, nil)
	if !strings.HasPrefix(res3[0].Content, `<runtime event="killed" tool="bash"`) {
		t.Fatalf("expected killed envelope from action=kill, got: %s", res3[0].Content)
	}
}

package boundary_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cli "relay/ext/chat"
	"relay/ext/runtime"
	"relay/internal/trace"
)

func extractAttr(s, key string) string {
	re := regexp.MustCompile(key + `="([^"]*)"`)
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func TestBash_SoftTimeoutAutoBackgroundAndPollAndKill(t *testing.T) {
	t.Setenv("RELAY_TOOL_SHELL", buildTestShellBinary(t))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultShell(5 * time.Second, "")
	defer reg.Close()

	// 1. Soft timeout -> auto-backgrounded without killing child
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c1", Name: "bash",
		Input: map[string]any{"cmd": "echo start; sleep 0.15; echo done", "wait_ms": 40},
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
		Input: map[string]any{"job_id": jobID, "wait_ms": 2000},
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
		Input: map[string]any{"cmd": "sleep 30", "background": true},
	}}, nil, nil)
	jobID2 := extractAttr(res3[0].Content, "job_id")
	if jobID2 == "" {
		t.Fatalf("missing job_id2 in: %s", res3[0].Content)
	}
	res4, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c4", Name: "bash",
		Input: map[string]any{"job_id": jobID2, "kill": true},
	}}, nil, nil)
	if !strings.HasPrefix(res4[0].Content, `<runtime event="killed" tool="bash"`) {
		t.Fatalf("expected killed envelope, got: %s", res4[0].Content)
	}
}

func TestBash_HeadTailTruncationAndLogFile(t *testing.T) {
	t.Setenv("RELAY_TOOL_SHELL", buildTestShellBinary(t))
	reg := runtime.NewRegistry()
	reg.RegisterDefaultShell(5 * time.Second, "")
	defer reg.Close()

	// Emit ~40 KiB of deterministic text with distinct head & tail markers
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "c_trunc", Name: "bash",
		Input: map[string]any{"cmd": `python3 -c 'print("HEAD_MARK_" + "A"*40000 + "_TAIL_MARK")'`},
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

func buildTestCompactBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "relay-compact")
	cmd := exec.Command("go", "build", "-o", bin, "../../ext/relay-compact")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build relay-compact: %v\n%s", err, string(out))
	}
	return bin
}

func buildTestShellBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "relay-tool-shell")
	cmd := exec.Command("go", "build", "-o", bin, "../../ext/relay-tool-shell")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-shell: %v\n%s", err, string(out))
	}
	return bin
}

func buildTestRelayBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "relay")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/relay")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, string(out))
	}
	return bin
}

func writeCLITestProfile(t *testing.T, baseURL string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := map[string]any{
		"version": 3,
		"name":    "cli-policy-test",
		"provider": map[string]any{
			"protocol": "openai_chat",
			"base_url": baseURL,
			"model":    "gpt-test",
		},
		"options": map[string]any{"max_tokens": 128},
	}
	b, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SYSTEM.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCLI_RetryableBackoffAndNonRetryableStop(t *testing.T) {
	bin := buildTestRelayBinary(t)

	// 1. Two 429s then 200 OK -> succeeds automatically
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n <= 2 {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "ok",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "recovered"}}},
		})
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath:     bin,
		ProfileDir:     writeCLITestProfile(t, srv.URL),
		SessionDir:     t.TempDir(),
		MaxRetries:     3,
		RetryBaseDelay: 10 * time.Millisecond,
		Prompt:         "hello",
		Out:            &out,
		ErrOut:         &errOut,
	})
	if err != nil {
		t.Fatalf("expected retry recovery, got err=%v stderr=%s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "recovered") || calls.Load() != 3 {
		t.Fatalf("unexpected output/calls: out=%q calls=%d", out.String(), calls.Load())
	}

	// 2. 401 auth_error -> non-retryable, stops immediately after 1 call
	var authCalls atomic.Int32
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCalls.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv401.Close()

	var out2, errOut2 bytes.Buffer
	err2 := cli.RunChat(cli.ChatConfig{
		BinaryPath:     bin,
		ProfileDir:     writeCLITestProfile(t, srv401.URL),
		SessionDir:     t.TempDir(),
		MaxRetries:     3,
		RetryBaseDelay: 10 * time.Millisecond,
		Prompt:         "hello",
		Out:            &out2,
		ErrOut:         &errOut2,
	})
	if err2 == nil || authCalls.Load() != 1 {
		t.Fatalf("expected immediate stop on 401, got err=%v calls=%d", err2, authCalls.Load())
	}
}

func TestCLI_HardThresholdSingleCompaction(t *testing.T) {
	t.Setenv("RELAY_COMPACT", buildTestCompactBinary(t))
	bin := buildTestRelayBinary(t)

	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		inTok := 30
		if n >= 3 {
			inTok = 150 // crosses CompactAtInputTokens=100 on step 3
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      fmt.Sprintf("c%d", n),
			"usage":   map[string]any{"prompt_tokens": inTok, "completion_tokens": 5, "total_tokens": inTok + 5},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": fmt.Sprintf("reply-%d", n)}}},
		})
	}))
	defer srv.Close()

	sessDir := t.TempDir()
	var out, errOut bytes.Buffer
	in := strings.NewReader("turn1\nturn2\nturn3\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath:           bin,
		ProfileDir:           writeCLITestProfile(t, srv.URL),
		SessionDir:           sessDir,
		CompactAtInputTokens: 100,
		KeepLastSteps:        2,
		In:                   in,
		Out:                  &out,
		ErrOut:               &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if !strings.Contains(errOut.String(), "[compact] first_kept_id=") {
		t.Fatalf("expected compaction notice in stderr, got: %s", errOut.String())
	}
	l, err := trace.Open(sessDir)
	if err != nil {
		t.Fatalf("trace.Open failed: %v", err)
	}
	defer l.Close()
	entries := l.Entries()
	hasCompaction := false
	for _, e := range entries {
		if e.Type == trace.TypeCompaction && e.FirstKeptID != "" {
			hasCompaction = true
		}
	}
	if !hasCompaction {
		t.Fatalf("expected persisted Level-2 compaction entry in trace")
	}
}

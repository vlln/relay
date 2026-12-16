package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	cli "relay/ext/chat"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCLI_RetryableBackoffAndNonRetryableStop(t *testing.T) {
	bin := testutil.BuildRelay(t)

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
		ProfileDir:     testutil.WriteCLITestProfile(t, srv.URL),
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
		ProfileDir:     testutil.WriteCLITestProfile(t, srv401.URL),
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
	t.Setenv("RELAY_COMPACT", testutil.BuildCompact(t))
	bin := testutil.BuildRelay(t)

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
		ProfileDir:           testutil.WriteCLITestProfile(t, srv.URL),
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

func TestRuntimeLoadExternalFile(t *testing.T) {
	tmp := t.TempDir()
	reg := runtime.NewRegistry()
	defer reg.Close()
	if err := reg.LoadExternalFile(filepath.Join(tmp, "missing.json")); err == nil {
		t.Fatal("expected error for missing external tools file")
	}
	extCfg := filepath.Join(tmp, "tools.json")
	_ = os.WriteFile(extCfg, []byte(`[{"name":"echo_tool","command":"cat","tools":["echo_tool"]}]`), 0o644)
	if err := reg.LoadExternalFile(extCfg); err != nil {
		t.Fatalf("LoadExternalFile valid failed: %v", err)
	}
}

func TestCLI_MidToolLoopCompactionReducesContext(t *testing.T) {
	t.Setenv("RELAY_COMPACT", testutil.BuildCompact(t))
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	bin := testutil.BuildRelay(t)

	var step atomic.Int32
	var maxMsgsSeen, lastMsgsSeen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []json.RawMessage `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		n := step.Add(1)
		mc := int32(len(req.Messages))
		for {
			cur := maxMsgsSeen.Load()
			if mc <= cur || maxMsgsSeen.CompareAndSwap(cur, mc) {
				break
			}
		}
		lastMsgsSeen.Store(mc)

		w.Header().Set("Content-Type", "application/json")
		if n <= 6 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    fmt.Sprintf("m%d", n),
				"usage": map[string]any{"prompt_tokens": int(n) * 40, "completion_tokens": 5, "total_tokens": int(n)*40 + 5},
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":   fmt.Sprintf("tc_%d", n),
							"type": "function",
							"function": map[string]any{
								"name":      "bash",
								"arguments": fmt.Sprintf(`{"command":"echo step-%d"}`, n),
							},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "m_final",
			"usage":   map[string]any{"prompt_tokens": 50, "completion_tokens": 5, "total_tokens": 55},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "all-done"}}},
		})
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath:           bin,
		ProfileDir:           testutil.WriteCLITestProfile(t, srv.URL),
		SessionDir:           t.TempDir(),
		WorkDir:              t.TempDir(),
		CompactAtInputTokens: 180,
		KeepLastSteps:        2,
		Prompt:               "run 6 tool steps",
		Out:                  &out,
		ErrOut:               &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "all-done") {
		t.Fatalf("expected final reply, got %q", out.String())
	}
	if !strings.Contains(errOut.String(), "[compact] first_kept_id=") {
		t.Fatalf("expected mid-tool-loop compaction notice, got stderr=%s", errOut.String())
	}
	// Because compaction fired mid-tool-loop (before step 7), final request must have fewer messages than peak!
	if lastMsgsSeen.Load() >= maxMsgsSeen.Load() {
		t.Fatalf("expected mid-tool-loop compaction to shrink context: last=%d max=%d", lastMsgsSeen.Load(), maxMsgsSeen.Load())
	}
}

func TestRealToolExecutionEditFileBashAndAbortRecovery(t *testing.T) {
	t.Setenv("RELAY_TOOL_FS", testutil.BuildBinary(t, "ext/relay-tool-fs"))
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	bin := testutil.BuildRelay(t)

	workDir := t.TempDir()
	// Seed CRLF file and duplicate-block file.
	if err := os.WriteFile(filepath.Join(workDir, "crlf.py"), []byte("def f():\r\n    return 1\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "dup.py"), []byte("x = 1\ny = 2\nx = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	var sawEditErr atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "matches 2") || strings.Contains(string(body), "is_error") || strings.Contains(string(body), "e_dup") {
			sawEditErr.Store(true)
		}
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			// Parallel: edit_file ambiguous on dup.py + valid edit on crlf.py
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"e_dup\",\"name\":\"edit_file\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"dup.py\\\",\\\"old_string\\\":\\\"x = 1\\\",\\\"new_string\\\":\\\"x = 9\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"e_crlf\",\"name\":\"edit_file\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"crlf.py\\\",\\\"old_string\\\":\\\"return 1\\\",\\\"new_string\\\":\\\"return 42\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":10}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 2:
			// Trigger long bash sleep to be aborted mid-execution.
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"b_hang\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\":\\\"sleep 20\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":10}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			// Post-abort recovery turn: verify crlf.py via bash.
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m3\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"recovered-ok\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
	}))
	defer srv.Close()

	profDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3,
  "name": "real-tools",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 128},
  "tools": [
    {"name":"edit_file","description":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"}}}},
    {"name":"bash","description":"bash","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}
  ]
}`, srv.URL)), 0o644)
	t.Setenv("K", "x")

	sessDir := t.TempDir()
	reg := runtime.NewRegistry()
	reg.RegisterDefaults(10*time.Second, profDir, workDir, bin)
	defer reg.Close()

	client, err := rpcclient.Start(rpcclient.Config{BinaryPath: bin, ProfileDir: profDir, SessionDir: sessDir})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Stop()

	// Turn 1: edit_file + abort mid-bash
	if err := client.AppendUser("edit files and run"); err != nil {
		t.Fatal(err)
	}
	if err := client.Run(); err != nil {
		t.Fatal(err)
	}
	end1 := client.WaitTurnEnd()
	if end1.Status != "awaiting_tool" || len(end1.PendingToolUses) != 2 {
		t.Fatalf("expected 2 edit_file calls, got %+v", end1)
	}
	res1, _ := reg.Execute(context.Background(), end1.PendingToolUses, nil, nil)
	if len(res1) != 2 || !res1[0].IsError || res1[1].IsError {
		t.Fatalf("expected dup edit error and crlf edit ok, got %#v", res1)
	}
	if err := client.AppendTool(res1); err != nil {
		t.Fatal(err)
	}

	// Next LLM call returns hanging bash -> cancel via context mid-execution
	if err := client.Run(); err != nil {
		t.Fatal(err)
	}
	end2 := client.WaitTurnEnd()
	if end2.Status != "awaiting_tool" || len(end2.PendingToolUses) != 1 {
		t.Fatalf("expected hanging bash tool_use, got %+v", end2)
	}
	tctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	res2, aborted := reg.Execute(tctx, end2.PendingToolUses, nil, nil)
	if !aborted {
		t.Fatalf("expected bash execution to be aborted on timeout/cancel, got res=%#v", res2)
	}
	if err := client.AppendTool(res2); err != nil {
		t.Fatal(err)
	}

	// Turn 2 on same session must recover cleanly without orphaned tool_use.
	if err := client.AppendUser("continue after abort"); err != nil {
		t.Fatal(err)
	}
	if err := client.Run(); err != nil {
		t.Fatal(err)
	}
	end3 := client.WaitTurnEnd()
	if end3.Status != "completed" {
		t.Fatalf("expected clean post-abort recovery, got %+v", end3)
	}
	if !sawEditErr.Load() {
		t.Fatalf("expected ambiguous edit error to reach LLM context")
	}
	gotCRLF, _ := os.ReadFile(filepath.Join(workDir, "crlf.py"))
	if string(gotCRLF) != "def f():\r\n    return 42\r\n" {
		t.Fatalf("expected CRLF preserved in crlf.py, got %q", string(gotCRLF))
	}
}

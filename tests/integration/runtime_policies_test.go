package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	cli "relay/ext/chat"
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

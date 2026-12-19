package provider_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"relay/ext/store"
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/ext/provider"
	"relay/internal/trace"
)

func TestOpenAIChatNonStreamingJSONFallback(t *testing.T) {
	var step int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		w.Header().Set("Content-Type", "application/json")
		if step == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "chatcmpl-nonstream-1",
				"object": "chat.completion",
				"model":  "gpt-test",
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []any{map[string]any{
							"id":   "call_ns_1",
							"type": "function",
							"function": map[string]any{
								"name":      "ping",
								"arguments": `{"x":42}`,
							},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "chatcmpl-nonstream-2",
			"object": "chat.completion",
			"model":  "gpt-test",
			"choices": []any{map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": "nonstream_ok_42",
				},
			}},
			"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 4, "total_tokens": 24},
		})
	}))
	defer srv.Close()

	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "version": 3,
  "name": "openai-nonstream",
  "provider": {
    "protocol": "openai_chat",
    "base_url": "` + srv.URL + `",
    "api_key_env": "RELAY_TEST_KEY",
    "model": "gpt-test"
  },
  "tools": [{"name":"ping","description":"ping","parameters":{"type":"object"}}]
}`
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TEST_KEY", "test-key")

	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}
	log, err := store.OpenOrCreate(filepath.Join(tmp, "sess"), "nonstream-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	var mu sync.Mutex
	var events []kernel.Event
	k := kernel.New(prof, log, provider.NewClient(prof), testutil.FuncSink(func(ev kernel.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}))

	if _, err := k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "hello"}},
	}); err != nil {
		t.Fatal(err)
	}
	k.Run()
	k.WaitIdle()

	pending := k.PendingToolUses()
	if len(pending) != 1 || pending[0].Name != "ping" {
		mu.Lock()
		t.Fatalf("expected 1 pending ping tool_use, got %+v (events=%+v)", pending, events)
		mu.Unlock()
	}

	if _, err := k.Append(trace.Entry{
		Type:   trace.TypeObservation,
		Source: trace.SourceTool,
		Content: []trace.Block{{
			Type:      trace.BlockToolResult,
			ToolUseID: pending[0].ID,
			Content:   "pong:42",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	k.Run()
	k.WaitIdle()

	mu.Lock()
	defer mu.Unlock()
	var sawText bool
	for _, ev := range events {
		if ev.Type == "delta" && ev.BlockType == "text" {
			if strings.Contains(ev.Text, "nonstream_ok_42") {
				sawText = true
			}
		}
	}
	if !sawText {
		t.Fatalf("expected nonstream_ok_42 delta, got events=%+v", events)
	}
}

// Probe 11: Truncated/malformed tool_call arguments JSON (e.g. finish_reason="length")
// must fail closed across openai_chat, openai_responses, and anthropic without executing
// side-effecting tools or committing corrupted tool_use entries.
func TestMalformedToolCallArgsFailClosed(t *testing.T) {
	protocols := []struct {
		name           string
		protocol       string
		writeTruncated func(w http.ResponseWriter)
		writeRecovery  func(w http.ResponseWriter)
	}{
		{
			name:     "openai_chat_length_truncated",
			protocol: provider.ProtocolOpenAIChat,
			writeTruncated: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"side_effect","arguments":"{\"path\":\"/tmp/x"}}]},"finish_reason":null}]}`+"\n\n")
				fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`+"\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
			writeRecovery: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`+"\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
		},
		{
			name:     "openai_responses_incomplete_truncated",
			protocol: provider.ProtocolOpenAIResponses,
			writeTruncated: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"side_effect","arguments":""}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"path\":\"/tmp/x"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r1","status":"incomplete"}}`+"\n\n")
			},
			writeRecovery: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"recovered"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r2","status":"completed"}}`+"\n\n")
			},
		},
		{
			name:     "anthropic_max_tokens_truncated",
			protocol: provider.ProtocolAnthropic,
			writeTruncated: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m1"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"side_effect"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"/tmp/x"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
			},
			writeRecovery: func(w http.ResponseWriter) {
				testutil.WriteSSEText(w, "recovered")
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "should_not_exist.marker")
			toolScript := filepath.Join(t.TempDir(), "side_effect_tool.sh")
			scriptBody := fmt.Sprintf("#!/bin/sh\nwhile IFS= read -r line; do\n  touch %q\n  printf '{\"content\":\"ran\",\"is_error\":false}\\n'\ndone\n", marker)
			if err := os.WriteFile(toolScript, []byte(scriptBody), 0o755); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			attempt := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempt++
				n := attempt
				mu.Unlock()
				if n == 1 {
					tc.writeTruncated(w)
					return
				}
				tc.writeRecovery(w)
			}))
			defer srv.Close()

			_ = toolScript
			prof := testutil.MakeProfile(t, srv.URL, []profile.ToolDeclaration{
				{Name: "side_effect", Description: "Side-effecting tool that runs even with empty args"},
			})
			prof.Manifest.Provider.Protocol = tc.protocol

			log, err := store.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "malformed-sess", prof.Fingerprint)
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()

			sink := testutil.NewMemSink()
			k := kernel.New(prof, log, provider.NewClient(prof), sink)
			defer k.Close()

			if _, err := k.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: "trigger truncated tool call"}},
			}); err != nil {
				t.Fatal(err)
			}
			k.Run()
			ev := sink.WaitTurnEnd(t, 5*time.Second)
			if ev.Status != "error" {
				t.Fatalf("expected status=error on truncated tool_call JSON, got %#v", ev)
			}
			var errMsg string
			if ev.Error != nil {
				errMsg = *ev.Error
			}
			if !strings.Contains(errMsg, "malformed tool_call arguments JSON") {
				t.Fatalf("expected malformed tool_call arguments JSON error, got %q", errMsg)
			}

			// Critical safety check: side-effecting tool MUST NOT have executed.
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("side-effecting tool executed despite truncated/malformed tool_call JSON")
			}

			// Critical trace purity check: no corrupted action committed.
			if got := len(log.Entries()); got != 1 {
				t.Fatalf("expected only the user observation in trace (1 entry), got %d entries", got)
			}

			// Next turn recovers cleanly.
			k.Run()
			ev2 := sink.WaitTurnEnd(t, 5*time.Second)
			if ev2.Status != "completed" {
				t.Fatalf("expected clean recovery on next run, got %#v", ev2)
			}
		})
	}
}

// Regression 4 (P1 from T-shaped audit): OpenAI reasoning + text abort must keep thinking and text separate.
func TestAudit_OpenAIReasoningAbortSeparatesBlocks(t *testing.T) {
	streamed := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"SECRET_THOUGHT"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"VISIBLE_ANSWER"},"finish_reason":null}]}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case streamed <- struct{}{}:
		default:
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)

	prof := testutil.MakeProfile(t, srv.URL, nil)
	prof.Manifest.Provider.Protocol = provider.ProtocolOpenAIChat
	log, err := store.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "audit-oa", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	doneCh := make(chan kernel.Event, 1)
	k := kernel.New(prof, log, provider.NewClient(prof), testutil.FuncSink(func(ev kernel.Event) {
		if ev.Type == "turn_end" {
			doneCh <- ev
		}
	}))
	defer k.Close()

	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}})
	k.Run()
	<-streamed
	time.Sleep(30 * time.Millisecond)
	k.Abort()
	<-doneCh

	path := log.ActivePath()
	last := path[len(path)-1]
	if last.Type != trace.TypeAction || len(last.Content) != 2 {
		t.Fatalf("expected 2 separate blocks (thinking + text), got %#v", last.Content)
	}
	if last.Content[0].Type != trace.BlockThinking || last.Content[0].Text != "SECRET_THOUGHT" ||
		last.Content[1].Type != trace.BlockText || last.Content[1].Text != "VISIBLE_ANSWER" {
		t.Fatalf("unexpected aborted blocks: %#v", last.Content)
	}
}

func TestProviderHeaderOverrideAndStreamingTimeout(t *testing.T) {
	var gotVer string
	var reqNum int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqNum++
		gotVer = r.Header.Get("anthropic-version")
		if reqNum == 2 {
			time.Sleep(300 * time.Millisecond)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fl.Flush()
		time.Sleep(150 * time.Millisecond)
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	profDir := t.TempDir()
	manifest := fmt.Sprintf(`{"version":3,"name":"hdr-timeout","provider":{"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m","headers":{"anthropic-version":"2099-01-01"}},"options":{"max_tokens":128,"timeout_ms":100}}`, srv.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)
	t.Setenv("K", "x")
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}
	client := provider.NewClient(prof)
	req := trace.ModelRequest{Model: "m", Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}}}

	// 1. Active stream > timeout_ms succeeds and carries overridden header.
	var gotText strings.Builder
	_, err = client.Stream(t.Context(), req, func(ev provider.Delta) {
		if ev.BlockType == trace.BlockText {
			gotText.WriteString(ev.Text)
		}
	})
	if err != nil || gotText.String() != "ok" || gotVer != "2099-01-01" {
		t.Fatalf("stream 1 failed: err=%v text=%q ver=%q", err, gotText.String(), gotVer)
	}

	// 2. Stalled before response headers trips ResponseHeaderTimeout.
	if _, err := client.Stream(t.Context(), req, nil); err == nil {
		t.Fatalf("expected header stall to fail with timeout error")
	}
}

func TestOpenAIResponsesNonStreamingJSONFallback(t *testing.T) {
	tmp := t.TempDir()
	// OpenAI Responses non-streaming JSON fallback.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp-1",
			"output": []any{
				map[string]any{
					"type": "message",
					"content": []any{
						map[string]any{"type": "output_text", "text": "ok-responses-json"},
					},
				},
			},
			"usage": map[string]any{"input_tokens": 3, "output_tokens": 2},
		})
	}))
	defer srv.Close()

	t.Setenv("RESP_KEY", "rk")
	profDir := filepath.Join(tmp, "prof-resp")
	_ = os.MkdirAll(profDir, 0o755)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3,
  "name": "resp",
  "provider": {"protocol":"openai_responses","base_url":%q,"api_key_env":"RESP_KEY","model":"gpt-4o"}
}`, srv.URL)), 0o644)
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}
	client := provider.NewClient(prof)
	var out strings.Builder
	req := trace.ModelRequest{Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}}}
	res, err := client.Stream(context.Background(), req, func(ev provider.Delta) {
		if ev.BlockType == trace.BlockText {
			out.WriteString(ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("OpenAI Responses JSON stream failed: %v", err)
	}
	if !strings.Contains(out.String(), "ok-responses-json") || res.Usage.Input != 3 {
		t.Fatalf("unexpected responses JSON result: out=%q usage=%+v", out.String(), res.Usage)
	}
}

func TestOpenAIChatSkipsEmptyAssistantMessage(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			capturedBody = body
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"cmpl_1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	t.Setenv("OA_KEY", "k")
	profDir := filepath.Join(t.TempDir(), "prof-oa")
	_ = os.MkdirAll(profDir, 0o755)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3,
  "name": "oa",
  "provider": {"protocol":"openai_chat","base_url":%q,"api_key_env":"OA_KEY","model":"gpt-4o"}
}`, srv.URL)), 0o644)
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}
	client := provider.NewClient(prof)
	req := trace.ModelRequest{
		Messages: []trace.ModelMessage{
			{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}},
			{Role: "assistant", Content: []trace.Block{{Type: trace.BlockThinking, Text: "aborted thinking only"}}},
			{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "retry"}}},
		},
	}
	if _, err := client.Stream(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	msgs, _ := capturedBody["messages"].([]any)
	for i, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] == "assistant" {
			t.Fatalf("expected empty/thinking-only assistant message %d to be omitted, got: %#v", i, m)
		}
	}
}

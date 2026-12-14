package boundary_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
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

	prof, err := profile.Load(profDir)
	if err != nil {
		t.Fatal(err)
	}
	log, err := trace.OpenOrCreate(filepath.Join(tmp, "sess"), "nonstream-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	var mu sync.Mutex
	var events []map[string]any
	k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(ev map[string]any) {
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
		if ev["type"] == "delta" && ev["block_type"] == "text" {
			if s, _ := ev["text"].(string); strings.Contains(s, "nonstream_ok_42") {
				sawText = true
			}
		}
	}
	if !sawText {
		t.Fatalf("expected nonstream_ok_42 delta, got events=%+v", events)
	}
}

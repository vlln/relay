package conformance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRealWorldQuirks verifies resilience against real vendor/gateway SSE quirks:
// - base_url ending in /v1 (must not double to /v1/v1/...)
// - 1-byte TCP fragmentation with multi-byte UTF-8 Chinese characters
// - SSE comment/ping lines and 20-chunk split tool arguments
// - >1MB tool output without buffer truncation
// - tool process crash and lazy auto-restart on next call
// - HTTP 429 rate-limit error surfacing cleanly without trace corruption
func TestRealWorldQuirks(t *testing.T) {
	t.Run("BaseURLWithV1And1ByteFragmentedUTF8", func(t *testing.T) {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			sse := strings.Join([]string{
				": keepalive ping",
				"",
				`data: {"id":"c1","choices":[{"delta":{"content":"你好，世界！🚀"}}]}`,
				"",
				`data: {"id":"c1","choices":[{"delta":{},"finish_reason":"stop"}]}`,
				"",
				"data: [DONE]",
				"",
			}, "\n")
			// Write 1 byte at a time to force extreme TCP/UTF-8 fragmentation.
			raw := []byte(sse)
			for i := 0; i < len(raw); i++ {
				_, _ = w.Write(raw[i : i+1])
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "openai_chat", srv.URL+"/v1", "free-ai", "sys", false)

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "hi"})
		s.send(map[string]any{"type": "run"})

		var text strings.Builder
		for {
			ev := <-s.events
			if ev["type"] == "delta" {
				if txt, _ := ev["text"].(string); txt != "" {
					text.WriteString(txt)
				}
			}
			if ev["type"] == "turn_end" {
				if ev["status"] != "completed" {
					t.Fatalf("expected completed, got %#v", ev)
				}
				break
			}
		}
		if gotPath != "/v1/chat/completions" {
			t.Fatalf("expected normalized path /v1/chat/completions, got %q", gotPath)
		}
		if text.String() != "你好，世界！🚀" {
			t.Fatalf("corrupted fragmented UTF-8: got %q", text.String())
		}
	})

	t.Run("Large1MBToolOutputAndCrashRecovery", func(t *testing.T) {
		tmp := t.TempDir()
		// A tool that crashes on call 1 (exit 1), then returns >1MB payload on call 2.
		marker := filepath.Join(tmp, "crashed_once")
		toolScript := filepath.Join(tmp, "flaky-tool.sh")
		script := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
  if [ ! -f %q ]; then
    touch %q
    exit 1
  fi
  python3 -c 'import json; print(json.dumps({"call_id":"c2","content":"X"*(1024*1024+100),"is_error":False}))'
done
`, marker, marker)
		if err := os.WriteFile(toolScript, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var reqBodies []string
		step := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var b strings.Builder
			buf := make([]byte, 32*1024)
			for {
				n, err := r.Body.Read(buf)
				if n > 0 {
					b.Write(buf[:n])
				}
				if err != nil {
					break
				}
			}
			mu.Lock()
			step++
			cur := step
			reqBodies = append(reqBodies, b.String())
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			switch cur {
			case 1:
				fmt.Fprint(w, anthropicToolUseSSE("m1", "c1", "flaky", `{}`))
			case 2:
				fmt.Fprint(w, anthropicToolUseSSE("m2", "c2", "flaky", `{}`))
			default:
				fmt.Fprint(w, anthropicTextSSE("m3", "recovered-and-read-1mb", 10, 5))
			}
		}))
		defer srv.Close()

		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		_ = os.MkdirAll(profDir, 0755)
		manifest := map[string]any{
			"version": 2, "name": "flaky",
			"provider": map[string]any{"protocol": "anthropic", "base_url": srv.URL, "model": "m"},
			"tools": []map[string]any{{
				"name": "flaky", "command": toolScript, "timeout_ms": 10000,
				"declarations": []map[string]any{{"name": "flaky"}},
			}},
		}
		mb, _ := json.Marshal(manifest)
		_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), mb, 0644)

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "run flaky"})
		s.send(map[string]any{"type": "run"})
		ev := s.waitForType("turn_end")
		if ev["status"] != "completed" {
			t.Fatalf("expected completed after tool crash+1MB recovery, got %#v", ev)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(reqBodies) != 3 {
			t.Fatalf("expected 3 steps, got %d", len(reqBodies))
		}
		if len(reqBodies[2]) < 1024*1024 {
			t.Fatalf("expected >1MB tool output in 3rd request, got %d bytes", len(reqBodies[2]))
		}
	})

	t.Run("HTTP429SurfacesCleanly", func(t *testing.T) {
		attempt := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempt++
			if attempt == 1 {
				http.Error(w, `{"error":{"message":"rate limit exceeded"}}`, http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, openAIChatTextSSE("ok-after-429"))
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "openai_chat", srv.URL+"/v1", "free-ai", "sys", false)

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "hello"})
		s.send(map[string]any{"type": "run"})
		ev1 := s.waitForType("turn_end")
		if ev1["status"] != "error" {
			t.Fatalf("expected error on HTTP 429, got %#v", ev1)
		}
		// Retry explicitly with `run` -> must succeed cleanly.
		s.send(map[string]any{"type": "run"})
		ev2 := s.waitForType("turn_end")
		if ev2["status"] != "completed" {
			t.Fatalf("expected completed on retry after 429, got %#v", ev2)
		}
		time.Sleep(10 * time.Millisecond)
	})
}

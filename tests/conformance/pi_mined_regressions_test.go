package conformance_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestPiMinedProductionRegressions locks 5 real kernel/protocol edge cases mined from
// Pi (pi-mono) production issues & compaction docs:
// 1. Same-tick double prompt burst (Pi #12186): 0ms back-to-back append+run pairs never fail with busy.
// 2. Compaction first_kept_id landing on tool_result (Pi compaction cut bug): orphan tool_result stripped.
// 3. CRLF split across TCP chunks in SSE (Pi #12224): \r at end of chunk 1, \n at start of chunk 2.
// 4. Thinking-only assistant response & empty tool input: zero crash, clean continuation.
// 5. Nested compactions & non-existent first_kept_id fallback.
func TestPiMinedProductionRegressions(t *testing.T) {
	t.Run("SameTickDoublePromptBurst", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(b))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, openAIChatTextSSE("ack-burst"))
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "openai_chat", srv.URL+"/v1", "m", "sys", false)

		s := startRPCSession(t, profDir, sessDir)
		// Fire two append+run pairs in the exact same burst with 0ms delay.
		s.send(map[string]any{"id": "a1", "type": "append", "content": "burst-one"})
		s.send(map[string]any{"id": "r1", "type": "run"})
		s.send(map[string]any{"id": "a2", "type": "append", "content": "burst-two"})
		s.send(map[string]any{"id": "r2", "type": "run"})

		// Must never emit busy error; both burst-one and burst-two must reach the model.
		var sawEnd bool
		for !sawEnd {
			ev := <-s.events
			if ev["type"] == "error" {
				t.Fatalf("unexpected error during same-tick burst: %#v", ev)
			}
			if ev["type"] == "turn_end" {
				if ev["status"] != "completed" {
					t.Fatalf("expected completed, got %#v", ev)
				}
				sawEnd = true
			}
		}
		mu.Lock()
		all := strings.Join(bodies, "\n")
		mu.Unlock()
		if !strings.Contains(all, "burst-one") || !strings.Contains(all, "burst-two") {
			t.Fatalf("dropped message in same-tick burst; captured bodies: %s", all)
		}
	})

	t.Run("CompactionCutOnOrphanToolResult", func(t *testing.T) {
		var mu sync.Mutex
		var reqBodies []string
		step := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			step++
			cur := step
			reqBodies = append(reqBodies, string(b))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if cur == 1 {
				fmt.Fprint(w, anthropicToolUseSSE("m1", "call_orphan", "echo", `{"msg":"hi"}`))
				return
			}
			fmt.Fprint(w, anthropicTextSSE(fmt.Sprintf("m%d", cur), "ok", 5, 5))
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "anthropic", srv.URL, "m", "sys", true)

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "trigger tool"})
		s.send(map[string]any{"type": "run"})

		var toolObsID string
		for {
			ev := <-s.events
			if ev["type"] == "trace" {
				entry := ev["entry"].(map[string]any)
				if entry["type"] == "observation" && entry["source"] == "tool" {
					toolObsID = entry["id"].(string)
				}
			}
			if ev["type"] == "turn_end" {
				if ev["status"] == "awaiting_tool" {
					s.send(map[string]any{
						"type": "append", "source": "tool",
						"content": []map[string]any{{"type": "tool_result", "tool_use_id": "call_orphan", "content": "ok"}},
					})
					s.send(map[string]any{"type": "run"})
					continue
				}
				break
			}
		}
		if toolObsID == "" {
			t.Fatalf("expected tool observation id")
		}

		// Malicious/bad compaction: first_kept_id points directly at the tool_result observation,
		// cutting off its preceding action(tool_use). Project() MUST strip the orphan tool_result.
		s.send(map[string]any{
			"type": "append", "kind": "compaction",
			"summary": "Compacted right before tool_result", "first_kept_id": toolObsID,
		})
		s.send(map[string]any{"type": "append", "content": "after bad cut"})
		s.send(map[string]any{"type": "run"})
		if ev := s.waitForType("turn_end"); ev["status"] != "completed" {
			t.Fatalf("turn after compaction cut failed: %#v", ev)
		}

		mu.Lock()
		lastBody := reqBodies[len(reqBodies)-1]
		mu.Unlock()
		if strings.Contains(lastBody, `"tool_result"`) || strings.Contains(lastBody, "call_orphan") {
			t.Fatalf("orphan tool_result leaked into outbound request after compaction cut: %s", lastBody)
		}
		if !strings.Contains(lastBody, "Compacted right before tool_result") || !strings.Contains(lastBody, "after bad cut") {
			t.Fatalf("expected compaction summary and new user prompt, got: %s", lastBody)
		}
	})

	t.Run("CRLFSplitAcrossSSEChunks", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				"data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"split-\"}}]}\r",
				"\n\r",
				"\ndata: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"crlf\"}}]}\r",
				"\n\r\n",
				"data: {\"id\":\"c1\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\r\n\r\n",
				"data: [DONE]\r\n\r\n",
			}
			for _, ch := range chunks {
				_, _ = w.Write([]byte(ch))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "openai_chat", srv.URL+"/v1", "m", "sys", false)

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "test crlf"})
		s.send(map[string]any{"type": "run"})

		var got strings.Builder
		for {
			ev := <-s.events
			if ev["type"] == "delta" {
				if txt, _ := ev["text"].(string); txt != "" {
					got.WriteString(txt)
				}
			}
			if ev["type"] == "turn_end" {
				if ev["status"] != "completed" {
					t.Fatalf("expected completed, got %#v", ev)
				}
				break
			}
		}
		if got.String() != "split-crlf" {
			t.Fatalf("expected 'split-crlf', got %q", got.String())
		}
	})

	t.Run("ThinkingOnlyActionAndNestedCompactions", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []string
		step := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			step++
			cur := step
			bodies = append(bodies, string(b))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if cur == 1 {
				// Thinking-only response (no text block).
				fmt.Fprint(w, "data: {\"id\":\"t1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"deep thought\"}}]}\n\ndata: {\"id\":\"t1\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			fmt.Fprint(w, openAIChatTextSSE(fmt.Sprintf("reply-%d", cur)))
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "openai_chat", srv.URL+"/v1", "m", "sys", false)

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "turn-1"})
		s.send(map[string]any{"type": "run"})
		if ev := s.waitForType("turn_end"); ev["status"] != "completed" {
			t.Fatalf("thinking-only turn failed: %#v", ev)
		}

		// Two nested compactions; second one has a non-existent first_kept_id -> must fall back cleanly.
		s.send(map[string]any{"type": "append", "kind": "compaction", "summary": "old summary", "first_kept_id": "nonexistent-1"})
		s.send(map[string]any{"type": "append", "kind": "compaction", "summary": "latest summary", "first_kept_id": "nonexistent-2"})
		s.send(map[string]any{"type": "append", "content": "turn-2"})
		s.send(map[string]any{"type": "run"})
		if ev := s.waitForType("turn_end"); ev["status"] != "completed" {
			t.Fatalf("turn after nested compactions failed: %#v", ev)
		}

		mu.Lock()
		last := bodies[len(bodies)-1]
		mu.Unlock()
		if !strings.Contains(last, "latest summary") || strings.Contains(last, "old summary") || strings.Contains(last, "turn-1") {
			t.Fatalf("nested compaction projection mismatch: %s", last)
		}
		// Ensure events.jsonl on disk is still valid NDJSON.
		raw, err := os.ReadFile(filepath.Join(sessDir, "records", "main.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		for i, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(ln), &obj); err != nil {
				t.Fatalf("invalid JSON line %d: %v", i+1, err)
			}
		}
	})
}

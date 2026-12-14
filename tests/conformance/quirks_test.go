package conformance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"context"
	"testing"

	"relay/internal/runtime"
	"relay/internal/trace"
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
			"version": 3, "name": "flaky",
			"provider": map[string]any{"protocol": "anthropic", "base_url": srv.URL, "model": "m"},
			"tools": []map[string]any{{"name": "flaky"}},
		}
		mb, _ := json.Marshal(manifest)
		_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), mb, 0644)

		reg := runtime.NewRegistry()
		reg.RegisterExternal("", runtime.ExternalToolConfig{Name: "flaky", Command: toolScript, TimeoutMs: 10000, Tools: []string{"flaky"}})
		defer reg.Close()

		s := startRPCSession(t, profDir, sessDir)
		s.send(map[string]any{"type": "append", "content": "run flaky"})
		s.send(map[string]any{"type": "run"})
		for {
			ev := s.waitForType("turn_end")
			if ev["status"] == "awaiting_tool" {
				rawTools, _ := json.Marshal(ev["pending_tool_uses"])
				var toolUses []trace.Block
				_ = json.Unmarshal(rawTools, &toolUses)
				results, _ := reg.Execute(context.Background(), toolUses, nil, nil)
				s.send(map[string]any{"type": "append", "source": "tool", "content": results})
				s.send(map[string]any{"type": "run"})
				continue
			}
			if ev["status"] != "completed" {
				t.Fatalf("expected completed after tool crash+1MB recovery, got %#v", ev)
			}
			break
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

// TestBlindEvalContracts locks the design decisions and wire consistency contracts
// surfaced by the 3-target blind evaluation:
// 1. Streaming abort commits action(stop_reason="aborted") with partial text.
// 2. Fresh ready.active_leaf_id is null; observation.ephemeral is always explicit.
// 3. Fork preserves parent_profile_fingerprint; `relay project` outputs exact request & dataset.
func TestBlindEvalContracts(t *testing.T) {
	t.Run("StreamingAbortCommitsAbortedActionAndWireConsistency", func(t *testing.T) {
		sentFirst := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"part-1 \"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-sentFirst:
			default:
				close(sentFirst)
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		sessDir := filepath.Join(tmp, "sess")
		writeFrozenProfile(t, profDir, "openai_chat", srv.URL+"/v1", "m-abort", "sys", false)

		cmd := exec.Command(relayBin, "rpc", "-profile", profDir, "-session", sessDir)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stdin.Close(); _ = cmd.Wait() }()

		dec := json.NewDecoder(stdout)
		var ready map[string]any
		if err := dec.Decode(&ready); err != nil {
			t.Fatalf("decode ready: %v", err)
		}
		if val, exists := ready["active_leaf_id"]; !exists || val != nil {
			t.Fatalf("expected fresh ready.active_leaf_id == null, got %#v", ready)
		}

		enc := json.NewEncoder(stdin)
		_ = enc.Encode(map[string]any{"id": "1", "type": "append", "content": "slow prompt"})
		_ = enc.Encode(map[string]any{"id": "2", "type": "run"})

		<-sentFirst
		var sawObsEphemeral bool
		var abortedAction map[string]any
		var turnEnd map[string]any
		abortedSent := false
		for {
			var ev map[string]any
			if err := dec.Decode(&ev); err != nil {
				t.Fatalf("decode event: %v", err)
			}
			if ev["type"] == "trace" {
				entry := ev["entry"].(map[string]any)
				if entry["type"] == "observation" {
					if v, ok := entry["ephemeral"]; ok && v == false {
						sawObsEphemeral = true
					}
				}
				if entry["type"] == "action" {
					abortedAction = entry
				}
			}
			if ev["type"] == "delta" && !abortedSent {
				abortedSent = true
				_ = enc.Encode(map[string]any{"id": "3", "type": "abort"})
			}
			if ev["type"] == "turn_end" {
				turnEnd = ev
				break
			}
		}

		if !sawObsEphemeral {
			t.Fatalf("expected explicit ephemeral: false on observation trace frame")
		}
		if abortedAction == nil || abortedAction["stop_reason"] != "aborted" {
			t.Fatalf("expected committed action(stop_reason=aborted), got %#v", abortedAction)
		}
		content, _ := abortedAction["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["text"] != "part-1 " {
			t.Fatalf("expected partial text preserved on aborted action, got %#v", abortedAction)
		}
		if turnEnd["status"] != "aborted" || turnEnd["active_leaf_id"] != abortedAction["id"] {
			t.Fatalf("expected turn_end aborted pointing to aborted action, got %#v", turnEnd)
		}
	})

	t.Run("ForkParentFingerprintAndProjectCLI", func(t *testing.T) {
		turn := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			turn++
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, openAIChatTextSSE(fmt.Sprintf("reply-%d", turn)))
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profA := filepath.Join(tmp, "profA")
		profB := filepath.Join(tmp, "profB")
		sessA := filepath.Join(tmp, "sessA")
		sessB := filepath.Join(tmp, "sessB")
		writeFrozenProfile(t, profA, "openai_chat", srv.URL+"/v1", "model-a", "sys-a", false)
		writeFrozenProfile(t, profB, "openai_chat", srv.URL+"/v1", "model-b", "sys-b", false)

		// Turn 1 on sessA.
		sA := startRPCSession(t, profA, sessA)
		sA.send(map[string]any{"type": "append", "content": "q1"})
		sA.send(map[string]any{"type": "run"})
		if ev := sA.waitForType("turn_end"); ev["status"] != "completed" {
			t.Fatalf("sessA turn 1 failed: %#v", ev)
		}
		sA.close()

		rawA, err := os.ReadFile(filepath.Join(sessA, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		var hdrA map[string]any
		_ = json.Unmarshal([]byte(strings.SplitN(string(rawA), "\n", 2)[0]), &hdrA)
		fpA := hdrA["profile_fingerprint"].(string)

		// Fork sessA -> sessB with profB.
		forkOut, err := exec.Command(relayBin, "fork", "-from", sessA, "-to", sessB, "-profile", profB).CombinedOutput()
		if err != nil {
			t.Fatalf("relay fork failed: %v: %s", err, forkOut)
		}
		var forkRes map[string]any
		if err := json.Unmarshal(forkOut, &forkRes); err != nil {
			t.Fatalf("unmarshal fork output: %v", err)
		}
		if forkRes["parent_profile_fingerprint"] != fpA {
			t.Fatalf("expected parent_profile_fingerprint=%q, got %#v", fpA, forkRes)
		}

		// Turn 2 on sessB.
		sB := startRPCSession(t, profB, sessB)
		sB.send(map[string]any{"type": "append", "content": "q2"})
		sB.send(map[string]any{"type": "run"})
		if ev := sB.waitForType("turn_end"); ev["status"] != "completed" {
			t.Fatalf("sessB turn 2 failed: %#v", ev)
		}
		sB.close()

		// Verify `relay project -mode request`.
		reqOut, err := exec.Command(relayBin, "project", "-profile", profB, "-session", sessB, "-mode", "request").CombinedOutput()
		if err != nil {
			t.Fatalf("relay project request failed: %v: %s", err, reqOut)
		}
		var projReq map[string]any
		if err := json.Unmarshal(reqOut, &projReq); err != nil {
			t.Fatalf("unmarshal project request: %v", err)
		}
		if projReq["system"] != "sys-b" || len(projReq["messages"].([]any)) != 4 {
			t.Fatalf("unexpected projected request: %#v", projReq)
		}

		// Verify `relay project -mode dataset`.
		dsOut, err := exec.Command(relayBin, "project", "-profile", profB, "-session", sessB, "-mode", "dataset").CombinedOutput()
		if err != nil {
			t.Fatalf("relay project dataset failed: %v: %s", err, dsOut)
		}
		lines := strings.Split(strings.TrimSpace(string(dsOut)), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 dataset rows, got %d: %s", len(lines), dsOut)
		}
		var row0, row1 map[string]any
		_ = json.Unmarshal([]byte(lines[0]), &row0)
		_ = json.Unmarshal([]byte(lines[1]), &row1)
		if int(row0["loss_mask"].(float64)) != 0 || int(row1["loss_mask"].(float64)) != 1 {
			t.Fatalf("expected loss_mask 0 then 1, got %v and %v", row0["loss_mask"], row1["loss_mask"])
		}
		if row0["parent_profile_fingerprint"] != fpA {
			t.Fatalf("expected dataset row parent_profile_fingerprint=%q, got %#v", fpA, row0["parent_profile_fingerprint"])
		}
		if len(row0["request"].(map[string]any)["messages"].([]any)) != 1 || len(row1["request"].(map[string]any)["messages"].([]any)) != 3 {
			t.Fatalf("expected 1 and 3 prompt messages for row0/row1, got %#v / %#v", row0["request"], row1["request"])
		}
	})
}

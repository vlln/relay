package relay_acp_test

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/testutil"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestPhiACPPiBashStreamingProgressTemporal verifies that `relay-tool-pi`'s bash tool
// streams live `in_progress` tool_call_update chunks strictly BEFORE command completion.
func TestPhiACPPiBashStreamingProgressTemporal(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_b1\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo STREAM_CHUNK_1; sleep 0.25; echo STREAM_CHUNK_2\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-stream-sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}

	var firstChunkAt, completedAt time.Time
	readUntil := func(wantID float64) map[string]any {
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok && u["sessionUpdate"] == "tool_call_update" {
						raw := sc.Text()
						if u["status"] == "in_progress" && strings.Contains(raw, "STREAM_CHUNK_1") && firstChunkAt.IsZero() {
							firstChunkAt = time.Now()
						}
						if u["status"] == "completed" && completedAt.IsZero() {
							completedAt = time.Now()
						}
					}
				}
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readUntil(1)
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessID := readUntil(2)["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "run slow bash"}},
	}})
	if r := readUntil(3); r["error"] != nil {
		t.Fatalf("unexpected prompt error: %#v", r)
	}
	_ = stdin.Close()
	_ = cmd.Wait()

	if firstChunkAt.IsZero() {
		t.Fatalf("expected live in_progress tool_call_update containing STREAM_CHUNK_1")
	}
	if completedAt.IsZero() || completedAt.Sub(firstChunkAt) < 100*time.Millisecond {
		t.Fatalf("expected STREAM_CHUNK_1 to arrive >=100ms before completed (delta=%v)", completedAt.Sub(firstChunkAt))
	}
}

// TestPhiACPMetamorphicBranchCheckoutAndCrossProcessReload verifies that branching via
// /checkout in one `relay acp` process persists on disk and replays ONLY the active branch
// (Turn 1 + Turn 3, excluding abandoned Turn 2) when loaded by a brand-new `relay acp` process.
func TestPhiACPMetamorphicBranchCheckoutAndCrossProcessReload(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		reply := fmt.Sprintf("BRANCH_REPLY_%d", n)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", reply)
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-branch-sessions")
	startACP := func() (*exec.Cmd, func(any), func(float64) (map[string]any, string), func()) {
		cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
		cmd.Env = append(os.Environ(),
			"ANTHROPIC_API_KEY=test-key",
			"ANTHROPIC_BASE_URL="+stub.URL,
			"RELAY_HOME="+filepath.Join(tmp, "home"),
		)
		stdin, _ := cmd.StdinPipe()
		stdout, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		send := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = stdin.Write(append(b, '\n'))
		}
		readUntil := func(wantID float64) (map[string]any, string) {
			var txt strings.Builder
			for sc.Scan() {
				var m map[string]any
				if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
					t.Fatalf("invalid json: %v", err)
				}
				if m["method"] == "session/update" {
					if p, ok := m["params"].(map[string]any); ok {
						if u, ok := p["update"].(map[string]any); ok {
							if c, ok := u["content"].(map[string]any); ok {
								if s, _ := c["text"].(string); s != "" {
									txt.WriteString(s)
								}
							}
						}
					}
					continue
				}
				if id, ok := m["id"].(float64); ok && id == wantID {
					return m, txt.String()
				}
			}
			t.Fatalf("EOF waiting for id %v", wantID)
			return nil, ""
		}
		closeFn := func() {
			_ = stdin.Close()
			_ = cmd.Wait()
		}
		return cmd, send, readUntil, closeFn
	}

	// Process 1: Turn 1 -> capture Turn 1 leaf -> Turn 2 -> /checkout <turn1_leaf> -> Turn 3 (forks b1).
	_, send1, read1, close1 := startACP()
	send1(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	read1(1)
	send1(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	r2, _ := read1(2)
	sessID := r2["result"].(map[string]any)["sessionId"].(string)

	send1(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "TURN_1_PROMPT"}},
	}})
	read1(3)
	send1(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "/tree"}},
	}})
	_, tree1 := read1(4)
	// Extract the HEAD entry id from the line containing "<- HEAD".
	var turn1ID string
	for _, line := range strings.Split(tree1, "\n") {
		if strings.Contains(line, "<- HEAD") {
			if fields := strings.Fields(line); len(fields) > 0 {
				turn1ID = fields[0]
			}
		}
	}
	if turn1ID == "" {
		t.Fatalf("failed to parse turn1 HEAD id from /tree:\n%s", tree1)
	}

	send1(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "TURN_2_ABANDONED"}},
	}})
	read1(5)

	send1(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "/checkout " + turn1ID}},
	}})
	_, coOut := read1(6)
	if !strings.Contains(coOut, "[checkout]") {
		t.Fatalf("unexpected /checkout output: %q", coOut)
	}

	send1(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "TURN_3_NEW_BRANCH"}},
	}})
	read1(7)
	close1()

	// Process 2 (fresh binary): session/load MUST replay Turn 1 + Turn 3, NOT Turn 2.
	_, send2, read2, close2 := startACP()
	defer close2()
	send2(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	read2(1)
	send2(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{
		"sessionId": sessID, "cwd": workDir,
	}})
	rLoad, replayText := read2(2)
	if rLoad["error"] != nil {
		t.Fatalf("cross-process session/load failed: %#v", rLoad)
	}
	if !strings.Contains(replayText, "BRANCH_REPLY_1") || !strings.Contains(replayText, "BRANCH_REPLY_3") {
		t.Fatalf("expected Turn 1 and Turn 3 in active branch replay, got:\n%s", replayText)
	}
	if strings.Contains(replayText, "BRANCH_REPLY_2") || strings.Contains(replayText, "TURN_2_ABANDONED") {
		t.Fatalf("abandoned Turn 2 leaked into active branch replay:\n%s", replayText)
	}
}

// TestPhiACPAdversarialInputsAndPiImageReadSpec checks:
//  1. Path traversal / unknown session/load returns error with zero ghost history chunks.
//  2. Spec check: toolschema.Pi() specifies `read` supports images (png/jpg/gif/webp) as attachments;
//     when ACP client advertises fs.readTextFile=true, reading a .png MUST NOT call text-only fs/read_text_file.
func TestPhiACPAdversarialInputsAndPiImageReadSpec(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write a valid 1x1 PNG.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err := os.WriteFile(filepath.Join(workDir, "dot.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_img\",\"name\":\"read\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"dot.png\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"img-done\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-adv-sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}

	calledTextFSForPNG := false
	readUntil := func(wantID float64) (map[string]any, int) {
		updates := 0
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "fs/read_text_file" {
				if p, ok := m["params"].(map[string]any); ok {
					if path, _ := p["path"].(string); strings.HasSuffix(path, ".png") {
						calledTextFSForPNG = true
					}
				}
				send(map[string]any{"jsonrpc": "2.0", "id": m["id"], "error": map[string]any{"code": -32000, "message": "not a text file"}})
				continue
			}
			if m["method"] == "session/update" {
				updates++
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m, updates
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil, updates
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": true, "writeTextFile": true}}},
	})
	readUntil(1)

	// Adversarial path traversal session/load -> error, zero updates.
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": "../escape", "cwd": workDir}})
	rTrav, upd := readUntil(2)
	if rTrav["error"] == nil || upd != 0 {
		t.Fatalf("expected error + 0 updates for traversal load, got resp=%#v updates=%d", rTrav, upd)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	rNew, _ := readUntil(3)
	sessID := rNew["result"].(map[string]any)["sessionId"].(string)

	// Read dot.png under clientCapabilities.fs.readTextFile=true.
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "inspect dot.png"}},
	}})
	readUntil(4)
	_ = stdin.Close()
	_ = cmd.Wait()

	if calledTextFSForPNG {
		t.Fatalf("SPEC VIOLATION: pi `read` on binary image dot.png was routed to text-only ACP fs/read_text_file instead of relay-tool-pi image handler")
	}
}

package relay_acp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/testutil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestPhiR2ACPClientFSUnsavedBufferEditConsistency verifies that when an ACP client
// advertises fs.readTextFile=true and fs.writeTextFile=true and holds an unsaved editor
// buffer differing from disk, `pi`'s read and edit tools operate on a consistent view
// of the file (editing text just returned by `read` succeeds and writes back through
// fs/write_text_file rather than failing against stale disk content).
func TestPhiR2ACPClientFSUnsavedBufferEditConsistency(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	diskPath := filepath.Join(workDir, "app.go")
	if err := os.WriteFile(diskPath, []byte("line1\nold_on_disk\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var bufMu sync.Mutex
	clientBuffers := map[string]string{
		diskPath: "line1\nunsaved_in_editor\nline3\n",
	}
	var fsReadCalls, fsWriteCalls atomic.Int32

	var step atomic.Int32
	var editToolIsErr atomic.Bool
	var editToolContent string
	var contentMu sync.Mutex

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1:
			// Model calls pi `read` on app.go
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_r1\",\"name\":\"read\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"app.go\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 2:
			// Model calls pi `edit` replacing the unsaved buffer text it just saw from `read`
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":8}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_e1\",\"name\":\"edit\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"app.go\\\",\\\"edits\\\":[{\\\"oldText\\\":\\\"unsaved_in_editor\\\",\\\"newText\\\":\\\"edited_in_editor\\\"}]}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":12}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m3\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"edit-turn-done\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-fs-edit-sessions")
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
	readUntil := func(wantID float64) map[string]any {
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			method, _ := m["method"].(string)
			switch method {
			case "fs/read_text_file":
				fsReadCalls.Add(1)
				p, _ := m["params"].(map[string]any)
				path, _ := p["path"].(string)
				bufMu.Lock()
				content := clientBuffers[path]
				bufMu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"content": content}})
				continue
			case "fs/write_text_file":
				fsWriteCalls.Add(1)
				p, _ := m["params"].(map[string]any)
				path, _ := p["path"].(string)
				content, _ := p["content"].(string)
				bufMu.Lock()
				clientBuffers[path] = content
				bufMu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{}})
				continue
			case "session/update":
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok && u["sessionUpdate"] == "tool_call_update" && u["toolCallId"] == "tu_e1" {
						if st, _ := u["status"].(string); st == "failed" || st == "completed" {
							if st == "failed" {
								editToolIsErr.Store(true)
							}
							contentMu.Lock()
							editToolContent = sc.Text()
							contentMu.Unlock()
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

	send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": 1,
			"clientCapabilities": map[string]any{
				"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
			},
		},
	})
	readUntil(1)

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	newResp := readUntil(2)
	sessID := newResp["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "read and edit app.go"}},
	}})
	readUntil(3)

	_ = stdin.Close()
	_ = cmd.Wait()

	if fsReadCalls.Load() < 1 {
		t.Fatalf("expected fs/read_text_file to be called at least once for read")
	}
	if editToolIsErr.Load() {
		contentMu.Lock()
		c := editToolContent
		contentMu.Unlock()
		t.Fatalf("pi edit failed on text returned by client fs/read_text_file (split-brain between client FS buffer and disk): %s", c)
	}
	if fsWriteCalls.Load() < 1 {
		t.Fatalf("expected pi edit to write updated buffer via client fs/write_text_file when clientFSWrite=true, got 0 calls")
	}
	bufMu.Lock()
	gotBuf := clientBuffers[diskPath]
	bufMu.Unlock()
	if !strings.Contains(gotBuf, "edited_in_editor") {
		t.Fatalf("expected client editor buffer to contain edited_in_editor, got %q", gotBuf)
	}
}

// TestPhiR2ACPSessionLoadErrorAtomicityNoGhostHistory verifies that if session/load fails
// during setupSession, ZERO session/update history notifications are leaked before the
// JSON-RPC error response.
func TestPhiR2ACPSessionLoadErrorAtomicityNoGhostHistory(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionsDir := filepath.Join(tmp, "acp-load-atomicity")

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"secret-history-turn\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	// Step 1: Create a real session with 1 completed turn on disk.
	cmd1 := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd1.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	stdin1, _ := cmd1.StdinPipe()
	stdout1, _ := cmd1.StdoutPipe()
	if err := cmd1.Start(); err != nil {
		t.Fatal(err)
	}
	sc1 := bufio.NewScanner(stdout1)
	send1 := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin1.Write(append(b, '\n'))
	}
	readUntil1 := func(wantID float64) map[string]any {
		for sc1.Scan() {
			var m map[string]any
			if json.Unmarshal(sc1.Bytes(), &m) != nil {
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m
			}
		}
		t.Fatalf("cmd1 EOF waiting for %v", wantID)
		return nil
	}
	send1(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readUntil1(1)
	send1(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessID := readUntil1(2)["result"].(map[string]any)["sessionId"].(string)
	send1(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "hello history"}},
	}})
	readUntil1(3)
	_ = stdin1.Close()
	_ = cmd1.Wait()

	// Step 2: Start a second ACP server with a broken --tools config so setupSession fails on session/load.
	cmd2 := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--tools", filepath.Join(tmp, "missing-tools.json"))
	cmd2.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	stdin2, _ := cmd2.StdinPipe()
	stdout2, _ := cmd2.StdoutPipe()
	if err := cmd2.Start(); err != nil {
		t.Fatal(err)
	}
	sc2 := bufio.NewScanner(stdout2)
	send2 := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin2.Write(append(b, '\n'))
	}
	send2(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	for sc2.Scan() {
		var m map[string]any
		if json.Unmarshal(sc2.Bytes(), &m) == nil {
			if id, ok := m["id"].(float64); ok && id == 1 {
				break
			}
		}
	}

	send2(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": workDir}})
	var updatesBeforeErr int
	var gotErrResp bool
	for sc2.Scan() {
		var m map[string]any
		if json.Unmarshal(sc2.Bytes(), &m) != nil {
			continue
		}
		if m["method"] == "session/update" {
			updatesBeforeErr++
			continue
		}
		if id, ok := m["id"].(float64); ok && id == 2 {
			if m["error"] == nil {
				t.Fatalf("expected session/load to return JSON-RPC error with missing --tools, got %v", m)
			}
			gotErrResp = true
			break
		}
	}
	_ = stdin2.Close()
	_ = cmd2.Wait()

	if !gotErrResp {
		t.Fatalf("did not receive JSON-RPC error response for failed session/load")
	}
	if updatesBeforeErr != 0 {
		t.Fatalf("failed session/load leaked %d ghost session/update notifications before returning error", updatesBeforeErr)
	}
}

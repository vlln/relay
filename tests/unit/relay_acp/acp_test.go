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
	"sync/atomic"
	"testing"
	"time"
)

func TestRelayACPEndToEndPermissionAllowRejectBusyAndEOF(t *testing.T) {
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	tmp := t.TempDir()
	relayBin := testutil.BuildRelay(t)
	acpBin := testutil.BuildBinary(t, "ext/relay-acp")

	// Workspace subdir to test Bug #4 (ACP session/new cwd propagation).
	workDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	markerFile := filepath.Join(workDir, "acp_marker.txt")

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1, 3, 5:
			// Relative path `acp_marker.txt` proves bash ran in session/new cwd!
			callID := fmt.Sprintf("call_acp_%d", n)
			cmdJSON, _ := json.Marshal("echo ok > acp_marker.txt && pwd")
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":10}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":\"bash\",\"input\":{}}}\n\n", callID)
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%q}}\n\n", fmt.Sprintf(`{"command":%s}`, string(cmdJSON)))
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":15}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		default:
			reply := fmt.Sprintf("done-step-%d", n)
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":12}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", reply)
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		}
	}))
	defer stub.Close()

	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "version": 3,
  "name": "acp-test",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"ACP_TEST_KEY","model":"claude-test"},
  "options": {"max_tokens": 1024},
  "tools": [{"name":"bash","description":"run shell","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}]
}`, stub.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	sessionsDir := filepath.Join(tmp, "sessions")
	cmd := exec.Command(acpBin, "--relay", relayBin, "--profile", profDir, "--sessions-dir", sessionsDir)
	cmd.Env = append(os.Environ(), "ACP_TEST_KEY=test-secret")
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

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("invalid JSON from relay-acp: %v (%s)", err, sc.Text())
		}
		return m
	}

	// 1. initialize
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	initResp := readMsg()
	if initResp["result"].(map[string]any)["protocolVersion"].(float64) != 1 {
		t.Fatalf("unexpected initialize response: %#v", initResp)
	}

	// 2. session/new with explicit workspace cwd
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessResp := readMsg()
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	// 3. Turn 1: reject permission + test Bug #3b (concurrent prompt rejected as busy while blocked on permission).
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "run bash"}}},
	})
	sawPermReq := false
	sawBusyErr := false
	sawDeniedUpdate := false
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			sawPermReq = true
			// Fire concurrent prompt on same session while permission is pending.
			send(map[string]any{
				"jsonrpc": "2.0", "id": 33, "method": "session/prompt",
				"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "concurrent"}}},
			})
			busyMsg := readMsg()
			if busyMsg["error"] == nil {
				t.Fatalf("expected busy error for concurrent session/prompt, got %#v", busyMsg)
			}
			sawBusyErr = true
			send(map[string]any{
				"jsonrpc": "2.0", "id": msg["id"],
				"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject-once"}},
			})
			continue
		}
		if msg["method"] == "session/update" {
			raw, _ := json.Marshal(msg)
			if strings.Contains(string(raw), `permission_denied`) {
				sawDeniedUpdate = true
			}
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 3 {
			break
		}
	}
	if !sawPermReq || !sawBusyErr || !sawDeniedUpdate {
		t.Fatalf("expected perm=%v busy=%v denied=%v", sawPermReq, sawBusyErr, sawDeniedUpdate)
	}
	if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
		t.Fatalf("marker file should not exist after permission rejection")
	}

	// 4. Turn 2: allow permission -> relative path acp_marker.txt created inside workDir (proves Bug #4 fixed).
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "try again"}}},
	})
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			send(map[string]any{
				"jsonrpc": "2.0", "id": msg["id"],
				"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-once"}},
			})
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 4 {
			break
		}
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected marker file in session/new cwd (%s) after allow-once, got err=%v", markerFile, err)
	}

	// 5. Counterexample (Bug #3a): close client stdin while relay-acp is blocked on session/request_permission -> MUST exit cleanly without deadlocking!
	send(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "hang test"}}},
	})
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			break
		}
	}
	_ = stdin.Close()
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case <-waitCh:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("relay-acp deadlocked on stdin EOF while waiting for session/request_permission")
	}
}

func TestRelayACPSessionLoadFSDelegationAndMCPServers(t *testing.T) {
	tmp := t.TempDir()
	relayBin := testutil.BuildRelay(t)
	mcpBin := testutil.BuildBinary(t, "ext/relay-mcp")
	acpBin := testutil.BuildBinary(t, "ext/relay-acp")

	// HTTP MCP server passed via ACP session/new mcpServers
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "m", "version": "1"}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []map[string]any{
				{"name": "ide_ping", "description": "ping", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
			}}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "from_acp_mcp"}}, "isError": false}})
		}
	}))
	defer mcpSrv.Close()

	var step atomic.Int32
	llmStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1:
			// Emit read_file + write_file + ide_ping in one batch to verify FS delegation + MCP server attachment.
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c_r\",\"name\":\"read_file\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"virtual.txt\\\"}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c_w\",\"name\":\"write_file\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"out.txt\\\",\\\"content\\\":\\\"ide_written\\\"}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c_m\",\"name\":\"ide_ping\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":10}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		default:
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":10}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"reply-%d\"}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		}
	}))
	defer llmStub.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "acp-full",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 512},
  "tools": [
    {"name":"read_file","description":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},
    {"name":"write_file","description":"write","parameters":{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}},
    {"name":"ide_ping","description":"mcp","parameters":{"type":"object","properties":{}}}
  ]
}`, llmStub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessionsDir := filepath.Join(tmp, "sessions")
	workDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(workDir, 0o755)

	startACP := func() (*exec.Cmd, *bufio.Scanner, func(any)) {
		c := exec.Command(acpBin, "--relay", relayBin, "--mcp-bin", mcpBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
		c.Env = append(os.Environ(), "K=x")
		in, _ := c.StdinPipe()
		out, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		send := func(v any) {
			if v == nil {
				_ = in.Close()
				return
			}
			b, _ := json.Marshal(v)
			_, _ = in.Write(append(b, '\n'))
		}
		return c, sc, send
	}

	readMsg := func(sc *bufio.Scanner) map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad JSON: %v", err)
		}
		return m
	}

	// Instance 1: FS delegation + mcpServers attachment
	cmd1, sc1, send1 := startACP()
	send1(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": 1,
			"clientCapabilities": map[string]any{
				"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
			},
		},
	})
	init1 := readMsg(sc1)
	if !init1["result"].(map[string]any)["agentCapabilities"].(map[string]any)["loadSession"].(bool) {
		t.Fatalf("expected loadSession=true capability")
	}

	send1(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{
			"cwd":        workDir,
			"mcpServers": []map[string]any{{"name": "ide-mcp", "url": mcpSrv.URL}},
		},
	})
	sessID := readMsg(sc1)["result"].(map[string]any)["sessionId"].(string)

	send1(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "do fs and mcp"}}},
	})
	sawFSRead, sawFSWrite, sawMCPResult := false, false, false
	for {
		m := readMsg(sc1)
		switch m["method"] {
		case "fs/read_text_file":
			sawFSRead = true
			send1(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"content": "FROM_IDE_BUFFER"}})
		case "fs/write_text_file":
			sawFSWrite = true
			send1(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{}})
		case "session/update":
			raw, _ := json.Marshal(m)
			if strings.Contains(string(raw), "from_acp_mcp") {
				sawMCPResult = true
			}
		default:
			if id, ok := m["id"].(float64); ok && int(id) == 3 {
				goto doneTurn1
			}
		}
	}
doneTurn1:
	send1(nil)
	_ = cmd1.Wait()
	if !sawFSRead || !sawFSWrite || !sawMCPResult {
		t.Fatalf("expected fsRead=%v fsWrite=%v mcpResult=%v", sawFSRead, sawFSWrite, sawMCPResult)
	}

	// Instance 2: brand-new relay-acp process calls session/load -> must replay history and continue!
	cmd2, sc2, send2 := startACP()
	defer func() { send2(nil); _ = cmd2.Wait() }()
	send2(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg(sc2)

	send2(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": workDir}})
	replayedUser, replayedAgent, replayedTool := false, false, false
	for {
		m := readMsg(sc2)
		if m["method"] == "session/update" {
			u := m["params"].(map[string]any)["update"].(map[string]any)
			switch u["sessionUpdate"] {
			case "user_message_chunk":
				replayedUser = true
			case "agent_message_chunk":
				replayedAgent = true
			case "tool_call_update":
				replayedTool = true
			}
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 2 {
			if m["error"] != nil {
				t.Fatalf("session/load failed: %#v", m)
			}
			break
		}
	}
	if !replayedUser || !replayedAgent || !replayedTool {
		t.Fatalf("session/load missed history replay: user=%v agent=%v tool=%v", replayedUser, replayedAgent, replayedTool)
	}

	// Continue conversation on loaded session
	send2(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "continue"}}},
	})
	for {
		m := readMsg(sc2)
		if id, ok := m["id"].(float64); ok && int(id) == 3 {
			if m["result"].(map[string]any)["stopReason"] != "end_turn" {
				t.Fatalf("unexpected stopReason after session/load: %#v", m)
			}
			break
		}
	}
}

func TestRelayACPDynamicMCPToolsDeclaredToLLM(t *testing.T) {
	tmp := t.TempDir()
	relayBin := testutil.BuildRelay(t)
	mcpBin := testutil.BuildBinary(t, "ext/relay-mcp")
	acpBin := testutil.BuildBinary(t, "ext/relay-acp")

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "m", "version": "1"}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []map[string]any{
				{"name": "dynamic_ide_tool", "description": "Injected by ACP mcpServers", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}},
			}}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "dyn_ok"}}, "isError": false}})
		}
	}))
	defer mcpSrv.Close()

	var sawDynamicTool atomic.Bool
	llmStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, tl := range body.Tools {
			if tl.Name == "dynamic_ide_tool" {
				sawDynamicTool.Store(true)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer llmStub.Close()

	// Base manifest intentionally does NOT pre-declare dynamic_ide_tool!
	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "acp-dyn-mcp",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 256},
  "tools": []
}`, llmStub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessionsDir := filepath.Join(tmp, "sessions")
	c := exec.Command(acpBin, "--relay", relayBin, "--mcp-bin", mcpBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
	c.Env = append(os.Environ(), "K=x")
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = c.Wait() }()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in.Write(append(b, '\n'))
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
		}
		var m map[string]any
		_ = json.Unmarshal(sc.Bytes(), &m)
		return m
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg()
	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{
			"cwd":        tmp,
			"mcpServers": []map[string]any{{"name": "dyn", "url": mcpSrv.URL}},
		},
	})
	sessID := readMsg()["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "hi"}}}})
	for {
		m := readMsg()
		if id, ok := m["id"].(float64); ok && int(id) == 3 {
			break
		}
	}
	if !sawDynamicTool.Load() {
		t.Fatalf("Bug 2 reproduced: LLM request did not receive dynamic_ide_tool declared via ACP session/new mcpServers")
	}

	// Also verify session/load on the same session succeeds without profile_fingerprint mismatch!
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": tmp}})
	for {
		m := readMsg()
		if m["method"] == "session/update" {
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 4 {
			if m["error"] != nil {
				t.Fatalf("session/load after dynamic mcpServers failed: %#v", m)
			}
			break
		}
	}
}

func TestRelayACP_RapidCancelLoadReentrancyAndSlowMCPBackpressure(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	mcpBin := testutil.BuildBinary(t, "ext/relay-mcp")
	acpBin := testutil.BuildBinary(t, "ext/relay-acp")

	// Slow HTTP MCP server emitting 128 KiB tool output and respecting slow delay.
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "slow", "version": "1"}}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "slow_big", "description": "slow big", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			time.Sleep(150 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Repeat("Z", 128*1024)}}}})
		}
	}))
	defer mcpSrv.Close()

	var step atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 4 {
			testutil.WriteAnthropicToolUseSSE(w, fmt.Sprintf("m%d", n), 10, 5,
				testutil.SSEToolCall{ID: fmt.Sprintf("c%d", n), Name: "slow_big", Input: map[string]any{}},
			)
			return
		}
		testutil.WriteAnthropicTextSSE(w, "m_done", 10, 5, "reentrant-ok")
	}))
	defer llmSrv.Close()

	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	sessRoot := filepath.Join(tmp, "sessions")
	_ = os.MkdirAll(profDir, 0o755)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3,
  "name": "acp-stress",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"ACP_KEY","model":"m"},
  "options": {"max_tokens": 128}
}`, llmSrv.URL)), 0o644)
	t.Setenv("ACP_KEY", "k")

	cmd := exec.Command(acpBin, "--relay", relayBin, "--mcp-bin", mcpBin, "--profile", profDir, "--sessions-dir", sessRoot, "--auto-approve", "--cancel-grace", "50ms")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	msgs := make(chan map[string]any, 64)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				msgs <- m
			}
		}
		close(msgs)
	}()

	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	waitID := func(id string) map[string]any {
		deadline := time.After(8 * time.Second)
		for {
			select {
			case m, ok := <-msgs:
				if !ok {
					t.Fatalf("acp stdout closed waiting for id=%s", id)
				}
				if got, _ := m["id"].(string); got == id {
					return m
				}
			case <-deadline:
				t.Fatalf("timeout waiting for id=%s", id)
			}
		}
	}

	send(map[string]any{"jsonrpc": "2.0", "id": "init", "method": "initialize", "params": map[string]any{}})
	waitID("init")

	mcpCfg := []map[string]any{{"name": "slow", "url": mcpSrv.URL}}
	send(map[string]any{"jsonrpc": "2.0", "id": "new", "method": "session/new", "params": map[string]any{"cwd": tmp, "mcpServers": mcpCfg}})
	newResp := waitID("new")
	sessID := newResp["result"].(map[string]any)["sessionId"].(string)

	// Rapidly fire prompt -> immediate cancel -> re-entrant session/load 3 times back-to-back.
	for round := 0; round < 3; round++ {
		pid := fmt.Sprintf("p_%d", round)
		send(map[string]any{"jsonrpc": "2.0", "id": pid, "method": "session/prompt", "params": map[string]any{
			"sessionId": sessID,
			"prompt":    []any{map[string]any{"type": "text", "text": "go"}},
		}})
		time.Sleep(35 * time.Millisecond)
		send(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sessID}})
		waitID(pid)

		lid := fmt.Sprintf("l_%d", round)
		send(map[string]any{"jsonrpc": "2.0", "id": lid, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": tmp, "mcpServers": mcpCfg}})
		lResp := waitID(lid)
		if lResp["error"] != nil {
			t.Fatalf("round %d re-entrant session/load failed: %v", round, lResp["error"])
		}
	}

	// Final prompt must complete cleanly after all rapid cancel/load cycles.
	step.Store(4)
	send(map[string]any{"jsonrpc": "2.0", "id": "p_final", "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "finish"}},
	}})
	fResp := waitID("p_final")
	if fResp["error"] != nil {
		t.Fatalf("final prompt failed: %v", fResp["error"])
	}
}

func TestRelayACPSubcommandZeroConfigAndBranchSlash(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("Always stay concise."), 0o644); err != nil {
		t.Fatal(err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"zero-config-ok\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-sessions")
	// Invoke first-class `relay acp` WITHOUT --profile and WITHOUT --relay.
	cmd := exec.Command(relayBin, "acp", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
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

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readUntilID := func(wantID float64) (map[string]any, string) {
		var text strings.Builder
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						if u["sessionUpdate"] == "agent_message_chunk" {
							if c, ok := u["content"].(map[string]any); ok {
								if s, _ := c["text"].(string); s != "" {
									text.WriteString(s)
								}
							}
						}
					}
				}
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m, text.String()
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil, ""
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	initResp, _ := readUntilID(1)
	if initResp["error"] != nil {
		t.Fatalf("initialize error: %#v", initResp)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessResp, _ := readUntilID(2)
	if sessResp["error"] != nil {
		t.Fatalf("session/new zero-config error: %#v", sessResp)
	}
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "hello"}},
	}})
	promptResp, reply := readUntilID(3)
	if promptResp["error"] != nil || !strings.Contains(reply, "zero-config-ok") {
		t.Fatalf("unexpected prompt resp=%#v reply=%q", promptResp, reply)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "/tree"}},
	}})
	_, treeOut := readUntilID(4)
	if !strings.Contains(treeOut, "[tree]") || !strings.Contains(treeOut, "<- HEAD") {
		t.Fatalf("expected /tree output, got %q", treeOut)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "/checkout root"}},
	}})
	_, coOut := readUntilID(5)
	if !strings.Contains(coOut, "[checkout] branch=") {
		t.Fatalf("expected /checkout output, got %q", coOut)
	}

	// Reload the same session in zero-config mode.
	send(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/load", "params": map[string]any{
		"sessionId": sessID,
		"cwd":       workDir,
	}})
	loadResp, _ := readUntilID(6)
	if loadResp["error"] != nil {
		t.Fatalf("session/load zero-config error: %#v", loadResp)
	}

	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("relay acp exited with error: %v", err)
	}
}

func TestRelayACPPiToolsetEndToEnd(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(workDir, "hello.txt")
	if err := os.WriteFile(targetFile, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1:
			// Verify only the 4 pi tools (read, bash, edit, write) are declared.
			var body struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			names := make(map[string]bool)
			for _, td := range body.Tools {
				names[td.Name] = true
			}
			if len(names) != 4 || !names["read"] || !names["bash"] || !names["edit"] || !names["write"] {
				t.Errorf("expected exactly 4 pi tools, got %v", names)
			}
			// Call pi's `edit` tool (edits[].oldText / newText schema).
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"edit\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"hello.txt\\\",\\\"edits\\\":[{\\\"oldText\\\":\\\"world\\\",\\\"newText\\\":\\\"relay-pi\\\"}]}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		default:
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":6}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"edited-via-pi\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		}
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-pi-sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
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

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readUntilID := func(wantID float64) (map[string]any, string) {
		var text strings.Builder
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						if u["sessionUpdate"] == "agent_message_chunk" {
							if c, ok := u["content"].(map[string]any); ok {
								if s, _ := c["text"].(string); s != "" {
									text.WriteString(s)
								}
							}
						}
					}
				}
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m, text.String()
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil, ""
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readUntilID(1)
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessResp, _ := readUntilID(2)
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []any{map[string]any{"type": "text", "text": "edit hello.txt"}},
	}})
	promptResp, reply := readUntilID(3)
	if promptResp["error"] != nil || !strings.Contains(reply, "edited-via-pi") {
		t.Fatalf("unexpected resp=%#v reply=%q", promptResp, reply)
	}

	got, err := os.ReadFile(targetFile)
	if err != nil || string(got) != "hello relay-pi\n" {
		t.Fatalf("expected file edited via relay-tool-pi, got %q (err=%v)", string(got), err)
	}

	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("relay acp --tool-sets pi exited with error: %v", err)
	}
}

func TestRelayACPErrorPropagationClientFSOnPiAndNoOrphanDir(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. P0 #6: missing API key -> session/new returns error and leaves ZERO orphan session dirs.
	orphanDir := filepath.Join(tmp, "orphan-sessions")
	cmdNoKey := exec.Command(relayBin, "acp", "--sessions-dir", orphanDir)
	cmdNoKey.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(tmp, "empty-home"), "RELAY_HOME=" + filepath.Join(tmp, "empty-home")}
	in1, _ := cmdNoKey.StdinPipe()
	out1, _ := cmdNoKey.StdoutPipe()
	if err := cmdNoKey.Start(); err != nil {
		t.Fatal(err)
	}
	sc1 := bufio.NewScanner(out1)
	_, _ = in1.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n"))
	sc1.Scan()
	_, _ = in1.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":%q}}`, workDir) + "\n"))
	sc1.Scan()
	var errResp map[string]any
	_ = json.Unmarshal(sc1.Bytes(), &errResp)
	if errResp["error"] == nil {
		t.Fatalf("expected error on missing API key, got %#v", errResp)
	}
	_ = in1.Close()
	_ = cmdNoKey.Wait()
	if entries, _ := os.ReadDir(orphanDir); len(entries) != 0 {
		t.Fatalf("expected 0 orphan session dirs on failure, got %d", len(entries))
	}

	// 2. P0 #3 (provider 400 error -> JSON-RPC error) + P0 #5 (client FS read for pi `read`) + P1 #3 (available_commands_update).
	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		if n == 1 {
			// Call pi `read` tool to verify client fs/read_text_file is invoked.
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_r1\",\"name\":\"read\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"unsaved.txt\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		if n == 2 {
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"read-ok\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		// Step 3: HTTP 400 error must surface as JSON-RPC error, NOT stopReason=end_turn.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad request test"}}`))
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-reg-sessions")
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

	sawAvailCmds := false
	sawClientFSRead := false
	readUntil := func(wantID float64) map[string]any {
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "fs/read_text_file" {
				sawClientFSRead = true
				send(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"content": "from-editor-buffer"}})
				continue
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok && u["sessionUpdate"] == "available_commands_update" {
						sawAvailCmds = true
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
		"params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": true, "writeTextFile": true}}},
	})
	readUntil(1)

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessResp := readUntil(2)
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "read unsaved.txt"}},
	}})
	r3 := readUntil(3)
	if r3["error"] != nil {
		t.Fatalf("unexpected error on read turn: %#v", r3)
	}
	if !sawAvailCmds {
		t.Fatalf("expected available_commands_update notification")
	}
	if !sawClientFSRead {
		t.Fatalf("expected client fs/read_text_file to be invoked for pi read tool")
	}

	// Trigger HTTP 400 provider error -> must return JSON-RPC error!
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID, "prompt": []any{map[string]any{"type": "text", "text": "trigger 400"}},
	}})
	r4 := readUntil(4)
	if r4["error"] == nil {
		t.Fatalf("expected JSON-RPC error on provider HTTP 400, got %#v", r4)
	}

	_ = stdin.Close()
	_ = cmd.Wait()
}
